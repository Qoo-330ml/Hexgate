package payment

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

// --- M1 Tests: Amount, Crypto, XorPay ---

func TestAmountConversion(t *testing.T) {
	cases := []struct {
		cents int64
		yuan  string
	}{
		{0, "0.00"},
		{1, "0.01"},
		{10, "0.10"},
		{1500, "15.00"},
		{1550, "15.50"},
		{100000, "1000.00"},
	}
	for _, tc := range cases {
		if got := CentsToYuan(tc.cents); got != tc.yuan {
			t.Fatalf("CentsToYuan(%d) = %q, want %q", tc.cents, got, tc.yuan)
		}
		gotCents, err := YuanToCents(tc.yuan)
		if err != nil || gotCents != tc.cents {
			t.Fatalf("YuanToCents(%q) = (%d, %v), want (%d, nil)", tc.yuan, gotCents, err, tc.cents)
		}
	}
	if c, err := YuanToCents("15"); err != nil || c != 1500 {
		t.Fatalf("YuanToCents(15) = (%d, %v)", c, err)
	}
	if c, err := YuanToCents("15.5"); err != nil || c != 1550 {
		t.Fatalf("YuanToCents(15.5) = (%d, %v)", c, err)
	}
	for _, bad := range []string{"", "-1.00", "+1.00", "1.234", "1.", ".5", "abc", "1.2.3"} {
		if _, err := YuanToCents(bad); err == nil {
			t.Fatalf("YuanToCents(%q) expected error, got nil", bad)
		}
	}
	dl := AlipayDeeplink("https://qr.alipay.com/bax123")
	if !strings.HasPrefix(dl, "alipays://platformapi/startapp?appId=20000067&url=https%3A%2F%2Fqr.alipay.com") {
		t.Fatalf("unexpected deeplink: %s", dl)
	}
}

func TestProvisioningPayloadCryptoAndIDs(t *testing.T) {
	key, err := DeriveProvisioningKey([]byte("super-secret-master-key"))
	if err != nil || len(key) != 32 {
		t.Fatalf("DeriveProvisioningKey failed: len=%d err=%v", len(key), err)
	}
	orig := ProvisioningPayload{Username: "alice_99", Password: "MyPassword!23", Email: "alice@example.com"}
	enc1, err := EncryptProvisioningPayload(key, orig)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	enc2, err := EncryptProvisioningPayload(key, orig)
	if err != nil {
		t.Fatalf("encrypt 2: %v", err)
	}
	if enc1 == enc2 {
		t.Fatalf("expected distinct random nonces")
	}
	if strings.Contains(enc1, orig.Password) || strings.Contains(enc1, orig.Username) {
		t.Fatalf("ciphertext leaked plaintext")
	}
	dec, err := DecryptProvisioningPayload(key, enc1)
	if err != nil || *dec != orig {
		t.Fatalf("decrypt mismatch: got %+v err=%v", dec, err)
	}

	wrongKey, _ := DeriveProvisioningKey([]byte("wrong-master-key"))
	if _, err := DecryptProvisioningPayload(wrongKey, enc1); err == nil {
		t.Fatalf("expected decrypt failure with wrong key")
	}

	oid := GenerateOrderID(time.Now())
	if len(oid) != 20 || !strings.HasPrefix(oid, "HG") {
		t.Fatalf("unexpected order id: %q", oid)
	}
	tok, hash, err := GenerateQueryToken()
	if err != nil || len(tok) < 40 || len(hash) != 64 || HashQueryToken(tok) != hash {
		t.Fatalf("invalid query token: tok=%q hash=%q err=%v", tok, hash, err)
	}
}

func TestXorPayProviderSignaturesAndHTTP(t *testing.T) {
	const aid = "10086"
	const secret = "test_secret_xyz"

	wantMD5 := func(s string) string {
		sum := md5.Sum([]byte(s))
		return hex.EncodeToString(sum[:])
	}

	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/pay/"+aid:
			_ = r.ParseForm()
			expectedSign := wantMD5(r.Form.Get("name") + r.Form.Get("pay_type") + r.Form.Get("price") + r.Form.Get("order_id") + r.Form.Get("notify_url") + secret)
			if r.Form.Get("sign") != expectedSign {
				_, _ = w.Write([]byte(`{"status":"sign_error"}`))
				return
			}
			if mode == "fee_error" {
				_, _ = w.Write([]byte(`{"status":"fee_error"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"ok","aoid":"xp_aoid_001","expire_in":1800,"info":{"qr":"https://qr.alipay.com/testqr"}}`))

		case r.Method == http.MethodGet && r.URL.Path == "/api/query2/"+aid:
			oid := r.URL.Query().Get("order_id")
			if r.URL.Query().Get("sign") != wantMD5(oid+secret) {
				_, _ = w.Write([]byte(`{"status":"sign_error"}`))
				return
			}
			st := mode
			if st == "" {
				st = "payed"
			}
			_, _ = w.Write([]byte(`{"status":"` + st + `","aoid":"xp_aoid_001"}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/refund/xp_aoid_001":
			_ = r.ParseForm()
			if r.Form.Get("sign") != wantMD5(r.Form.Get("price")+secret) {
				_, _ = w.Write([]byte(`{"status":"sign_error"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"ok","message":"refunded"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	xp := NewXorPayProvider(XorPayConfig{AID: aid, AppSecret: secret, APIBase: srv.URL}, srv.Client())

	// CreateOrder success
	res, err := xp.CreateOrder(context.Background(), CreatePayRequest{
		OrderID: "HG261222150000ABCDEF", Name: "月度会员", PayType: "alipay",
		AmountCents: 1500, NotifyURL: "https://example.com/cb", ExpireSeconds: 1800,
	})
	if err != nil {
		t.Fatalf("CreateOrder failed: %v", err)
	}
	if res.ProviderOrderID != "xp_aoid_001" || res.QRCode != "https://qr.alipay.com/testqr" || !strings.HasPrefix(res.PayURL, "alipays://") {
		t.Fatalf("unexpected create response: %+v", res)
	}

	// CreateOrder fee_error
	mode = "fee_error"
	if _, err := xp.CreateOrder(context.Background(), CreatePayRequest{
		OrderID: "HG2", Name: "月度会员", PayType: "alipay", AmountCents: 1500, NotifyURL: "https://example.com/cb",
	}); !errors.Is(err, ErrProviderFeeInsufficient) {
		t.Fatalf("expected ErrProviderFeeInsufficient, got %v", err)
	}

	// QueryOrder
	mode = "payed"
	q, err := xp.QueryOrder(context.Background(), "HG261222150000ABCDEF")
	if err != nil || q.Status != RemoteStatusPaid {
		t.Fatalf("QueryOrder payed failed: %+v err=%v", q, err)
	}
	mode = "expire"
	q, err = xp.QueryOrder(context.Background(), "HG261222150000ABCDEF")
	if err != nil || q.Status != RemoteStatusExpired {
		t.Fatalf("QueryOrder expire failed: %+v err=%v", q, err)
	}

	// VerifyNotify valid & tampered
	form := url.Values{}
	form.Set("aoid", "xp_aoid_001")
	form.Set("order_id", "HG261222150000ABCDEF")
	form.Set("pay_price", "15.00")
	form.Set("pay_time", "2026-12-22 15:01:00")
	form.Set("sign", xp.SignNotify("xp_aoid_001", "HG261222150000ABCDEF", "15.00", "2026-12-22 15:01:00"))
	np, err := xp.VerifyNotify(form)
	if err != nil || np.PayPriceCents != 1500 || np.OrderID != "HG261222150000ABCDEF" {
		t.Fatalf("VerifyNotify valid failed: %+v err=%v", np, err)
	}
	form.Set("pay_price", "0.01")
	if _, err := xp.VerifyNotify(form); !errors.Is(err, ErrNotifySignatureInvalid) {
		t.Fatalf("expected ErrNotifySignatureInvalid on tampered price, got %v", err)
	}

	// Refund
	rf, err := xp.Refund(context.Background(), "xp_aoid_001", 1500)
	if err != nil || !rf.Success {
		t.Fatalf("Refund failed: %+v err=%v", rf, err)
	}
}

// --- Test Helpers for M2 / M3 / M5 ---

func openTestPaymentDB(t *testing.T) *gorm.DB {
	t.Helper()
	_ = database.Close()
	dbPath := filepath.Join(t.TempDir(), "payment_test.db")
	db, err := database.Init(database.Config{DBPath: dbPath})
	if err != nil {
		t.Fatalf("init db: %v", err)
	}
	if err := database.RepairCurrentSchema(db); err != nil {
		t.Fatalf("repair schema: %v", err)
	}
	t.Cleanup(func() {
		_ = database.Close()
	})
	return db
}

type mockEmbyClient struct {
	mu               sync.Mutex
	users            map[string]emby.User
	passwords        map[string]string
	disabled         map[string]bool
	failCreate       bool
	failPolicy       bool
	deletedIDs       []string
	createCalls      int
	lastPolicyAll    bool
	lastPolicyFolder []string
}

func newMockEmbyClient() *mockEmbyClient {
	return &mockEmbyClient{
		users: map[string]emby.User{
			"u-existing": {ID: "u-existing", Name: "bob"},
		},
		passwords: map[string]string{
			"bob": "bobpass123",
		},
		disabled: make(map[string]bool),
	}
}

func (m *mockEmbyClient) AuthenticateByName(_ context.Context, username, password string) (*emby.AuthenticatedUser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.passwords[username] != password || password == "" {
		return nil, errors.New("invalid credentials")
	}
	for _, u := range m.users {
		if strings.EqualFold(u.Name, username) {
			return &emby.AuthenticatedUser{ID: u.ID, Name: u.Name}, nil
		}
	}
	return nil, errors.New("user not found")
}

func (m *mockEmbyClient) Users(_ context.Context) ([]emby.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]emby.User, 0, len(m.users))
	for _, u := range m.users {
		out = append(out, u)
	}
	return out, nil
}

func (m *mockEmbyClient) CreateUser(_ context.Context, username, password string) (*emby.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createCalls++
	if m.failCreate {
		return nil, errors.New("emby create failed")
	}
	id := "u-new-" + username
	u := emby.User{ID: id, Name: username}
	m.users[id] = u
	m.passwords[username] = password
	return &u, nil
}

func (m *mockEmbyClient) SetUserLibraryPolicy(_ context.Context, _ string, enableAllFolders bool, enabledFolderIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failPolicy {
		return errors.New("policy write failed")
	}
	m.lastPolicyAll = enableAllFolders
	m.lastPolicyFolder = append([]string(nil), enabledFolderIDs...)
	return nil
}

func (m *mockEmbyClient) SetUserDisabled(_ context.Context, userID string, disabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.disabled[userID] = disabled
	return nil
}

func (m *mockEmbyClient) DeleteUser(_ context.Context, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletedIDs = append(m.deletedIDs, userID)
	delete(m.users, userID)
	return nil
}

type mockProvider struct {
	mu           sync.Mutex
	queryStatus  string
	failCreate   error
	failRefund   error
	refundCalled int
	lastRefund   int64
}

func (p *mockProvider) Name() string { return "xorpay" }

func (p *mockProvider) CreateOrder(_ context.Context, req CreatePayRequest) (*CreatePayResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failCreate != nil {
		return nil, p.failCreate
	}
	return &CreatePayResponse{
		ProviderOrderID: "aoid_" + req.OrderID,
		QRCode:          "https://qr.alipay.com/" + req.OrderID,
		PayURL:          AlipayDeeplink("https://qr.alipay.com/" + req.OrderID),
		ExpireIn:        req.ExpireSeconds,
		Raw:             `{"status":"ok"}`,
	}, nil
}

func (p *mockProvider) QueryOrder(_ context.Context, orderID string) (*QueryPayResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.queryStatus
	if st == "" {
		st = RemoteStatusPending
	}
	return &QueryPayResponse{Status: st, RawStatus: st, ProviderOrderID: "aoid_" + orderID, Raw: `{"status":"` + st + `"}`}, nil
}

func (p *mockProvider) VerifyNotify(form url.Values) (*NotifyPayload, error) {
	if form.Get("sign") != "valid" {
		return nil, ErrNotifySignatureInvalid
	}
	cents, err := YuanToCents(form.Get("pay_price"))
	if err != nil {
		return nil, err
	}
	return &NotifyPayload{
		ProviderOrderID: form.Get("aoid"),
		OrderID:         form.Get("order_id"),
		PayPriceCents:   cents,
		PayPriceRaw:     form.Get("pay_price"),
		PayTime:         time.Now(),
		Raw:             form.Encode(),
	}, nil
}

func (p *mockProvider) Refund(_ context.Context, _ string, amountCents int64) (*RefundResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refundCalled++
	p.lastRefund = amountCents
	if p.failRefund != nil {
		return &RefundResponse{Success: false, Raw: `{"status":"error"}`}, p.failRefund
	}
	return &RefundResponse{Success: true, Message: "ok", Raw: `{"status":"ok"}`}, nil
}

// --- M2 Tests: Concurrent Stock Reserve & CAS MarkPaid ---

func TestConcurrentStockReservationAndMarkPaidCAS(t *testing.T) {
	db := openTestPaymentDB(t)
	st := NewStore(db)
	ctx := context.Background()

	prod := &database.PaymentProduct{
		ID: "limited_2", Name: "限量2份", ProductType: ProductTypePlanRenew,
		PriceCents: 1500, DurationDays: 30, Enabled: true, Stock: 2,
	}
	if err := st.CreateProduct(ctx, prod); err != nil {
		t.Fatalf("create product: %v", err)
	}

	var wg sync.WaitGroup
	var okCount atomic.Int32
	var createdIDs sync.Map
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, h, _ := GenerateQueryToken()
			oid := GenerateOrderID(time.Now().Add(time.Duration(idx) * time.Second))
			err := st.CreateOrderWithReserve(ctx, &database.PaymentOrder{
				OrderID: oid, ProductID: prod.ID, ProductName: prod.Name, ProductType: prod.ProductType,
				OriginalAmountCents: 1500, AmountCents: 1500, Provider: "xorpay", PayType: "alipay",
				PayStatus: PayStatusUnpaid, GrantStatus: GrantStatusNone, QueryTokenHash: h,
				ExpiresAt: time.Now().Add(30 * time.Minute),
			}, true)
			if err == nil {
				okCount.Add(1)
				createdIDs.Store(oid, true)
			}
		}(i)
	}
	wg.Wait()

	if okCount.Load() != 2 {
		t.Fatalf("expected strictly 2 orders reserved, got %d", okCount.Load())
	}
	pAfter, _ := st.GetProduct(ctx, prod.ID)
	if pAfter.Reserved != 2 || pAfter.Sold != 0 {
		t.Fatalf("expected reserved=2 sold=0, got reserved=%d sold=%d", pAfter.Reserved, pAfter.Sold)
	}

	// Pick the 2 created orders: mark first paid concurrently (2 racers), expire second.
	var ids []string
	createdIDs.Range(func(k, _ any) bool { ids = append(ids, k.(string)); return true })

	var transitions atomic.Int32
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, tr, _, err := st.MarkPaidCAS(ctx, ids[0], "aoid_1", "notify", time.Now(), `{}`)
			if err == nil && tr {
				transitions.Add(1)
			}
		}()
	}
	wg.Wait()
	if transitions.Load() != 1 {
		t.Fatalf("expected exactly 1 MarkPaidCAS transition, got %d", transitions.Load())
	}

	expOK, err := st.ExpireOrderCAS(ctx, ids[1], "reconciler", "timeout")
	if err != nil || !expOK {
		t.Fatalf("ExpireOrderCAS failed: ok=%v err=%v", expOK, err)
	}

	pFinal, _ := st.GetProduct(ctx, prod.ID)
	if pFinal.Reserved != 0 || pFinal.Sold != 1 {
		t.Fatalf("expected final reserved=0 sold=1, got reserved=%d sold=%d", pFinal.Reserved, pFinal.Sold)
	}
}

// --- M3 Tests: GrantService All 4 Types + Rollback + Wipe Secret ---

func TestGrantServiceAllTypesAndRollback(t *testing.T) {
	db := openTestPaymentDB(t)
	st := NewStore(db)
	acctStore := database.NewEmbyUserAccountStore()
	groupStore := database.NewEmbyUserGroupStore()
	embyMock := newMockEmbyClient()
	key, _ := DeriveProvisioningKey([]byte("grant-test-key"))
	var poolReloaded atomic.Bool
	var alerts []string

	grant := NewGrantService(GrantServiceDeps{
		Store:        st,
		AccountStore: acctStore,
		GroupStore:   groupStore,
		EmbyClientFn: func() EmbyClient { return embyMock },
		ProvisionKey: key,
		OnPoolReload: func() { poolReloaded.Store(true) },
		OnAlert:      func(action, title, detail string) { alerts = append(alerts, action) },
	})
	ctx := context.Background()

	// 1) plan_new failure -> rollback DeleteUser + keep encrypted payload for retry
	enc, _ := EncryptProvisioningPayload(key, ProvisioningPayload{Username: "newbie", Password: "secretpassword", Email: "n@e.co"})
	_, h1, _ := GenerateQueryToken()
	embyMock.failPolicy = true
	ordNew := &database.PaymentOrder{
		OrderID: "HG_NEW_1", ProductID: "p_new", ProductName: "开号月卡", ProductType: ProductTypePlanNew,
		EntitlementSnapshotJSON: MarshalJSONString(EntitlementSnapshot{
			ProductType: ProductTypePlanNew, DurationDays: 30, LibraryScope: "selected", AllowedLibraryIDs: []string{"lib1"},
		}),
		EmbyUserName: "newbie", OriginalAmountCents: 1500, AmountCents: 1500, Provider: "xorpay", PayType: "alipay",
		PayStatus: PayStatusPaid, GrantStatus: GrantStatusNone, QueryTokenHash: h1, ProvisioningPayloadEnc: enc,
		ExpiresAt: time.Now().Add(time.Hour),
	}
	if err := db.Create(ordNew).Error; err != nil {
		t.Fatalf("create ordNew: %v", err)
	}
	if err := grant.Fulfill(ctx, ordNew.OrderID); err == nil {
		t.Fatalf("expected policy failure")
	}
	if len(embyMock.deletedIDs) != 1 {
		t.Fatalf("expected DeleteUser rollback on policy failure, got %v", embyMock.deletedIDs)
	}
	afterFail, _ := st.GetOrder(ctx, ordNew.OrderID)
	if afterFail.GrantStatus != GrantStatusFailed || afterFail.ProvisioningPayloadEnc == "" {
		t.Fatalf("failed grant should keep payload for retry: status=%s hasPayload=%v", afterFail.GrantStatus, afterFail.ProvisioningPayloadEnc != "")
	}

	// Retry once policy succeeds -> creates user, wipes encrypted payload, no password in grant_result
	embyMock.failPolicy = false
	if err := grant.Fulfill(ctx, ordNew.OrderID); err != nil {
		t.Fatalf("retry fulfill failed: %v", err)
	}
	afterDone, _ := st.GetOrder(ctx, ordNew.OrderID)
	if afterDone.GrantStatus != GrantStatusDone || afterDone.ProvisioningPayloadEnc != "" {
		t.Fatalf("expected done & wiped payload, got status=%s payload=%q", afterDone.GrantStatus, afterDone.ProvisioningPayloadEnc)
	}
	if strings.Contains(afterDone.GrantResultJSON, "secretpassword") {
		t.Fatalf("grant_result_json must never contain plaintext password")
	}
	if embyMock.lastPolicyAll || len(embyMock.lastPolicyFolder) != 1 || embyMock.lastPolicyFolder[0] != "lib1" {
		t.Fatalf("unexpected library policy: all=%v folders=%v", embyMock.lastPolicyAll, embyMock.lastPolicyFolder)
	}
	// Idempotent second call must not create user again
	callsBefore := embyMock.createCalls
	if err := grant.Fulfill(ctx, ordNew.OrderID); err != nil {
		t.Fatalf("idempotent fulfill err: %v", err)
	}
	if embyMock.createCalls != callsBefore {
		t.Fatalf("Fulfill was not idempotent")
	}

	// 2) plan_renew for already-expired user -> base = now + 30d
	past := time.Now().AddDate(0, 0, -10)
	_ = acctStore.SetExpiry(db, "u-existing", &past, false)
	_, h2, _ := GenerateQueryToken()
	ordRenew := &database.PaymentOrder{
		OrderID: "HG_RENEW_1", ProductID: "month_30", ProductName: "月卡", ProductType: ProductTypePlanRenew,
		EntitlementSnapshotJSON: MarshalJSONString(EntitlementSnapshot{ProductType: ProductTypePlanRenew, DurationDays: 30}),
		EmbyUserID:              "u-existing", EmbyUserName: "bob", OriginalAmountCents: 1500, AmountCents: 1500,
		Provider: "xorpay", PayType: "alipay", PayStatus: PayStatusPaid, GrantStatus: GrantStatusNone,
		QueryTokenHash: h2, ExpiresAt: time.Now().Add(time.Hour),
	}
	_ = db.Create(ordRenew).Error
	if err := grant.Fulfill(ctx, ordRenew.OrderID); err != nil {
		t.Fatalf("renew fulfill: %v", err)
	}
	acct, _ := acctStore.GetByEmbyUserID(db, "u-existing")
	if acct.ExpiresAt == nil || acct.ExpiresAt.Before(time.Now().AddDate(0, 0, 29)) {
		t.Fatalf("expected expiry ~+30d from now, got %v", acct.ExpiresAt)
	}

	// 3) whitelist -> permanent + group member + pool reload
	_, _ = groupStore.Create(db, "grp-wl", "白名单")
	_, h3, _ := GenerateQueryToken()
	ordWL := &database.PaymentOrder{
		OrderID: "HG_WL_1", ProductID: "wl_1", ProductName: "白名单", ProductType: ProductTypeWhitelist,
		EntitlementSnapshotJSON: MarshalJSONString(EntitlementSnapshot{ProductType: ProductTypeWhitelist, GroupID: "grp-wl"}),
		EmbyUserID:              "u-existing", EmbyUserName: "bob", OriginalAmountCents: 5000, AmountCents: 5000,
		Provider: "xorpay", PayType: "alipay", PayStatus: PayStatusPaid, GrantStatus: GrantStatusNone,
		QueryTokenHash: h3, ExpiresAt: time.Now().Add(time.Hour),
	}
	_ = db.Create(ordWL).Error
	if err := grant.Fulfill(ctx, ordWL.OrderID); err != nil {
		t.Fatalf("whitelist fulfill: %v", err)
	}
	acct, _ = acctStore.GetByEmbyUserID(db, "u-existing")
	if !acct.NeverExpires {
		t.Fatalf("expected NeverExpires=true after whitelist")
	}
	groupsMap, _ := groupStore.GroupsByUser(db)
	if len(groupsMap["u-existing"]) != 1 || groupsMap["u-existing"][0] != "白名单" {
		t.Fatalf("expected user in 白名单 group, got %v", groupsMap["u-existing"])
	}
	// Allow goroutine pool reload callback to fire.
	time.Sleep(20 * time.Millisecond)
	if !poolReloaded.Load() {
		t.Fatalf("expected OnPoolReload callback to be triggered")
	}
	if len(alerts) == 0 {
		t.Fatalf("expected grant_failed alert from step 1")
	}
}

// --- M5 Tests: Reconciler, Late Payment, Partial/Full Refund & Revocation ---

func TestReconcilerLatePaymentAndRefunds(t *testing.T) {
	db := openTestPaymentDB(t)
	st := NewStore(db)
	embyMock := newMockEmbyClient()
	prov := &mockProvider{}
	key, _ := DeriveProvisioningKey([]byte("reconcile-key"))
	var alerts []string

	cfg := RuntimeConfig{
		Payment: gcfg.PaymentConfig{
			Enabled:       true,
			RefundEnabled: true,
			XorPay:        gcfg.PaymentXorPayConfig{AID: "1", AppSecret: "s"},
		},
		NotifyBaseURL: "https://pay.example.com",
	}
	svc := NewService(cfg, ServiceDeps{
		Store:        st,
		ProviderFn:   func(gcfg.PaymentConfig) Provider { return prov },
		EmbyClientFn: func() EmbyClient { return embyMock },
		ProvisionKey: key,
		OnAlert:      func(action, title, detail string) { alerts = append(alerts, action) },
		SyncFulfill:  true,
	})
	rec := NewReconciler(svc)
	ctx := context.Background()

	// Seed a limited stock renew product.
	_ = st.CreateProduct(ctx, &database.PaymentProduct{
		ID: "renew_30", Name: "月卡", ProductType: ProductTypePlanRenew,
		PriceCents: 1500, DurationDays: 30, Enabled: true, Stock: 5,
	})

	// Create order 1 (will expire via reconciler, then receive late_payment notify).
	out1, err := svc.CreateOrder(ctx, CreateOrderInput{
		ProductID: "renew_30", Username: "bob", Password: "bobpass123", ClientIP: "1.2.3.4",
	})
	if err != nil {
		t.Fatalf("CreateOrder 1: %v", err)
	}
	// Backdate ExpiresAt so reconciler expires it.
	_ = db.Model(&database.PaymentOrder{}).Where("order_id = ?", out1.Order.OrderID).
		Update("expires_at", time.Now().Add(-5*time.Minute)).Error

	prov.queryStatus = RemoteStatusExpired
	sum := rec.RunOnce(ctx, time.Now())
	if sum.ExpiredClosed != 1 {
		t.Fatalf("expected 1 expired closed, got %+v", sum)
	}
	prodAfterExp, _ := st.GetProduct(ctx, "renew_30")
	if prodAfterExp.Reserved != 0 {
		t.Fatalf("expected reserved released to 0, got %d", prodAfterExp.Reserved)
	}

	// Late payment callback arrives for already-expired order -> still accepted with late_payment=true!
	lateForm := url.Values{}
	lateForm.Set("aoid", out1.Order.ProviderOrderID)
	lateForm.Set("order_id", out1.Order.OrderID)
	lateForm.Set("pay_price", "15.00")
	lateForm.Set("pay_time", "2026-12-22 15:30:00")
	lateForm.Set("sign", "valid")
	if err := svc.HandleXorPayNotify(ctx, lateForm); err != nil {
		t.Fatalf("late payment notify failed: %v", err)
	}
	ordLate, _ := st.GetOrder(ctx, out1.Order.OrderID)
	if ordLate.PayStatus != PayStatusPaid || ordLate.GrantStatus != GrantStatusDone || !ordLate.LatePayment {
		t.Fatalf("expected paid+done+late_payment, got %+v", ordLate)
	}
	foundLateAlert := false
	for _, a := range alerts {
		if a == "payment.late_payment" {
			foundLateAlert = true
		}
	}
	if !foundLateAlert {
		t.Fatalf("expected payment.late_payment alert, got %v", alerts)
	}

	// Partial refund (500 cents, no revoke) -> then remaining refund (1000 cents, with revoke).
	rf1, err := svc.RefundOrder(ctx, RefundOrderInput{
		OrderID: out1.Order.OrderID, AmountCents: 500, Reason: "部分补偿", RevokeEntitlement: false, Operator: "admin:root",
	})
	if err != nil || rf1.Order.PayStatus != PayStatusPartialRefunded || rf1.Order.RefundedCents != 500 || rf1.Order.GrantStatus != GrantStatusDone {
		t.Fatalf("partial refund unexpected: %+v err=%v", rf1, err)
	}
	// Over-refund must fail.
	if _, err := svc.RefundOrder(ctx, RefundOrderInput{
		OrderID: out1.Order.OrderID, AmountCents: 1001, Reason: "超退",
	}); !errors.Is(err, ErrRefundExceedsPaid) {
		t.Fatalf("expected ErrRefundExceedsPaid, got %v", err)
	}
	// Remaining refund with revoke -> refunded + grant_status=revoked + expiry rolled back 30 days.
	rf2, err := svc.RefundOrder(ctx, RefundOrderInput{
		OrderID: out1.Order.OrderID, AmountCents: 1000, Reason: "全额退完", RevokeEntitlement: true, Operator: "admin:root",
	})
	if err != nil || rf2.Order.PayStatus != PayStatusRefunded || rf2.Order.GrantStatus != GrantStatusRevoked {
		t.Fatalf("final refund unexpected: %+v err=%v", rf2, err)
	}
	acct, _ := database.NewEmbyUserAccountStore().GetByEmbyUserID(db, "u-existing")
	if acct.ExpiresAt == nil || acct.ExpiresAt.After(time.Now().Add(time.Hour)) {
		t.Fatalf("expected expiry rolled back ~now, got %v", acct.ExpiresAt)
	}

	// Verify audit trail captured events & refunds.
	_, events, refunds, err := svc.GetOrderWithDetails(ctx, out1.Order.OrderID)
	if err != nil || len(events) < 6 || len(refunds) != 2 {
		t.Fatalf("expected rich audit trail & 2 refunds, got events=%d refunds=%d err=%v", len(events), len(refunds), err)
	}

	// Stale unpaid order (>60s old) recovered via Reconciler query2.
	out2, err := svc.CreateOrder(ctx, CreateOrderInput{
		ProductID: "renew_30", Username: "bob", Password: "bobpass123", ClientIP: "5.6.7.8",
	})
	if err != nil {
		t.Fatalf("CreateOrder 2: %v", err)
	}
	_ = db.Model(&database.PaymentOrder{}).Where("order_id = ?", out2.Order.OrderID).
		Update("created_at", time.Now().Add(-2*time.Minute)).Error
	prov.queryStatus = RemoteStatusPaid
	sum2 := rec.RunOnce(ctx, time.Now())
	if sum2.PaidRecovered != 1 {
		t.Fatalf("expected reconciler to recover stale unpaid order, got %+v", sum2)
	}
	ord2, _ := st.GetOrder(ctx, out2.Order.OrderID)
	if ord2.PayStatus != PayStatusPaid || ord2.GrantStatus != GrantStatusDone || ord2.VerifySource != "query" {
		t.Fatalf("expected query-recovered fulfilled order, got %+v", ord2)
	}

	// Sanity check JSON marshaling of stats.
	stats, err := st.Stats(ctx, 7)
	if err != nil || stats.PaidOrders != 2 || stats.RefundedCents != 1500 || stats.NetCents != 1500 {
		b, _ := json.Marshal(stats)
		t.Fatalf("unexpected stats: %s err=%v", string(b), err)
	}
}

func TestReconciliationReportAnomaliesStockRepairAndCSV(t *testing.T) {
	db := openTestPaymentDB(t)
	st := NewStore(db)
	ctx := context.Background()
	now := time.Now()

	// Seed a limited-stock product with intentional reservation drift (reserved=3, actual=0).
	prod := &database.PaymentProduct{
		ID: "vip_limited", Name: "=VIP限额套餐", ProductType: ProductTypePlanRenew,
		PriceCents: 2000, DurationDays: 30, Enabled: true, Stock: 10, Reserved: 3, Sold: 2,
	}
	if err := st.CreateProduct(ctx, prod); err != nil {
		t.Fatalf("CreateProduct: %v", err)
	}

	paidAt := now.Add(-1 * time.Hour)
	orders := []database.PaymentOrder{
		{
			OrderID: "HG_R1", ProductID: "vip_limited", ProductName: "=VIP限额套餐", ProductType: ProductTypePlanRenew,
			EmbyUserID: "u1", EmbyUserName: "+alice", OriginalAmountCents: 2000, AmountCents: 2000, RefundedCents: 500,
			Currency: "CNY", Provider: "xorpay", PayType: "alipay", ProviderOrderID: "aoid_1",
			PayStatus: PayStatusPartialRefunded, GrantStatus: GrantStatusDone, VerifySource: "notify", QueryTokenHash: "hash_r1",
			PaidAt: &paidAt, ExpiresAt: now.Add(time.Hour), CreatedAt: paidAt, UpdatedAt: paidAt,
		},
		{
			OrderID: "HG_R2", ProductID: "vip_limited", ProductName: "=VIP限额套餐", ProductType: ProductTypePlanRenew,
			EmbyUserID: "u2", EmbyUserName: "bob", OriginalAmountCents: 2000, AmountCents: 2000,
			Currency: "CNY", Provider: "xorpay", PayType: "alipay", ProviderOrderID: "aoid_2",
			PayStatus: PayStatusPaid, GrantStatus: GrantStatusFailed, GrantAttempts: MaxAutoGrantAttempts,
			LastError: "emby timeout", VerifySource: "query", LatePayment: true, QueryTokenHash: "hash_r2",
			PaidAt: &paidAt, ExpiresAt: now.Add(-time.Minute), CreatedAt: paidAt, UpdatedAt: now,
		},
		{
			OrderID: "HG_R3", ProductID: "vip_limited", ProductName: "=VIP限额套餐", ProductType: ProductTypePlanRenew,
			EmbyUserID: "u3", EmbyUserName: "carol", OriginalAmountCents: 2000, AmountCents: 2000,
			Currency: "CNY", Provider: "xorpay", PayType: "alipay", ProviderOrderID: "aoid_3",
			PayStatus: PayStatusPaid, GrantStatus: GrantStatusPending, VerifySource: "notify", QueryTokenHash: "hash_r3",
			PaidAt: &paidAt, ExpiresAt: now.Add(time.Hour), CreatedAt: paidAt, UpdatedAt: now.Add(-10 * time.Minute),
		},
	}
	for i := range orders {
		if err := db.Create(&orders[i]).Error; err != nil {
			t.Fatalf("seed order %d: %v", i, err)
		}
	}
	// Backdate HG_R3 updated_at explicitly since GORM overrides UpdatedAt on Create.
	_ = db.Model(&database.PaymentOrder{}).Where("order_id = ?", "HG_R3").
		UpdateColumn("updated_at", now.Add(-10*time.Minute)).Error

	// Seed 1 succeeded refund + 1 failed refund.
	if err := db.Create(&database.PaymentRefund{
		ID: "RF_1", OrderID: "HG_R1", Provider: "xorpay", ProviderOrderID: "aoid_1",
		AmountCents: 500, Status: RefundStatusSuccess, Operator: "admin", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed refund 1: %v", err)
	}
	if err := db.Create(&database.PaymentRefund{
		ID: "RF_2", OrderID: "HG_R2", Provider: "xorpay", ProviderOrderID: "aoid_2",
		AmountCents: 2000, Status: RefundStatusFailed, Operator: "admin", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed refund 2: %v", err)
	}

	report, err := st.BuildReconciliationReport(ctx, 7, now)
	if err != nil {
		t.Fatalf("BuildReconciliationReport: %v", err)
	}
	if len(report.Daily) != 7 {
		t.Fatalf("expected 7 daily rows, got %d", len(report.Daily))
	}
	if report.Totals.PaidOrders != 3 || report.Totals.GMVCents != 6000 || report.Totals.RefundedCents != 500 || report.Totals.NetCents != 5500 {
		t.Fatalf("unexpected totals: %+v", report.Totals)
	}
	if report.Totals.PaidByNotify != 2 || report.Totals.PaidByQuery != 1 || report.Totals.LatePaymentOrders != 1 {
		t.Fatalf("unexpected source/late totals: %+v", report.Totals)
	}
	if report.DaysSinceLastPaid != 0 {
		t.Fatalf("expected DaysSinceLastPaid=0, got %d", report.DaysSinceLastPaid)
	}
	if len(report.Anomalies.FailedGrants) != 1 || report.Anomalies.FailedGrants[0].IssueCode != "grant_exhausted" {
		t.Fatalf("expected 1 exhausted failed grant, got %+v", report.Anomalies.FailedGrants)
	}
	if len(report.Anomalies.StuckGrants) != 1 || report.Anomalies.StuckGrants[0].OrderID != "HG_R3" {
		t.Fatalf("expected 1 stuck grant HG_R3, got %+v", report.Anomalies.StuckGrants)
	}
	if len(report.Anomalies.LatePayments) != 1 || len(report.Anomalies.RefundIssues) != 1 || len(report.Anomalies.StockDrifts) != 1 {
		t.Fatalf("expected late/refund/stock anomalies, got %+v", report.Anomalies)
	}

	// Repair stock drift and verify it clears.
	repaired, err := st.RepairStockReservations(ctx)
	if err != nil || len(repaired) != 1 || repaired[0].RecordedReserved != 3 || repaired[0].ActualReserved != 0 {
		t.Fatalf("RepairStockReservations unexpected: repaired=%+v err=%v", repaired, err)
	}
	after, err := st.InspectAnomalies(ctx, now)
	if err != nil || len(after.StockDrifts) != 0 {
		t.Fatalf("expected 0 stock drifts after repair, got %+v err=%v", after.StockDrifts, err)
	}

	// CSV export with BOM and formula-injection escaping.
	exportOrders, err := st.ListOrdersForReconcileExport(ctx, 30, now)
	if err != nil || len(exportOrders) != 3 {
		t.Fatalf("ListOrdersForReconcileExport: len=%d err=%v", len(exportOrders), err)
	}
	csvBytes, err := FormatReconcileCSV(exportOrders)
	if err != nil {
		t.Fatalf("FormatReconcileCSV: %v", err)
	}
	if len(csvBytes) < 3 || csvBytes[0] != 0xEF || csvBytes[1] != 0xBB || csvBytes[2] != 0xBF {
		t.Fatalf("expected UTF-8 BOM prefix")
	}
	csvStr := string(csvBytes)
	if !strings.Contains(csvStr, "'=VIP限额套餐") || !strings.Contains(csvStr, "'+alice") {
		t.Fatalf("expected formula-injection neutralization in CSV:\n%s", csvStr)
	}

	// InspectNotifyURL classification checks.
	urlCases := []struct {
		raw  string
		want string
	}{
		{"", "fail"},
		{"http://localhost:8080/api/public/pay/callback/xorpay", "fail"},
		{"https://127.0.0.1/api/public/pay/callback/xorpay", "fail"},
		{"https://192.168.1.10/api/public/pay/callback/xorpay", "fail"},
		{"http://pay.example.com/api/public/pay/callback/xorpay", "warn"},
		{"https://pay.example.com/api/public/pay/callback/xorpay", "pass"},
	}
	for _, tc := range urlCases {
		got, _ := InspectNotifyURL(tc.raw)
		if got != tc.want {
			t.Errorf("InspectNotifyURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestReconcilerAlertsOnExhaustedGrantAndFeeError(t *testing.T) {
	db := openTestPaymentDB(t)
	st := NewStore(db)
	ctx := context.Background()

	prov := &mockProvider{queryStatus: RemoteStatusFeeError}
	mockEmby := newMockEmbyClient()
	mockEmby.failPolicy = true // forces plan_new grant failure
	key, _ := DeriveProvisioningKey([]byte("reconciler-alert-key"))

	var alerts []string
	cfg := RuntimeConfig{
		Payment: gcfg.PaymentConfig{
			Enabled: true, Provider: "xorpay",
			XorPay: gcfg.PaymentXorPayConfig{AID: "1", AppSecret: "s", DefaultExpireSeconds: 1800, QueryIntervalSeconds: 60},
		},
		NotifyBaseURL: "https://pay.example.com",
	}
	svc := NewService(cfg, ServiceDeps{
		Store:        st,
		ProviderFn:   func(gcfg.PaymentConfig) Provider { return prov },
		EmbyClientFn: func() EmbyClient { return mockEmby },
		ProvisionKey: key,
		OnAlert:      func(action, title, detail string) { alerts = append(alerts, action) },
		SyncFulfill:  true,
	})
	rec := NewReconciler(svc)

	// 1. Overdue unpaid order triggers fee_error query response.
	now := time.Now()
	if err := db.Create(&database.PaymentOrder{
		OrderID: "HG_FEE1", ProductID: "p1", ProductName: "月卡", ProductType: ProductTypePlanRenew,
		EmbyUserID: "u1", EmbyUserName: "alice", AmountCents: 1500, OriginalAmountCents: 1500,
		Currency: "CNY", Provider: "xorpay", PayType: "alipay", ProviderOrderID: "aoid_fee1",
		PayStatus: PayStatusUnpaid, GrantStatus: GrantStatusNone, QueryTokenHash: "hash_fee1",
		ExpiresAt: now.Add(-time.Minute), CreatedAt: now.Add(-10 * time.Minute), UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed fee order: %v", err)
	}

	// 2. Paid order with 4 failed attempts (one more retry hits MaxAutoGrantAttempts=5).
	enc, _ := EncryptProvisioningPayload(key, ProvisioningPayload{Username: "newbie", Password: "secret123"})
	if err := db.Create(&database.PaymentOrder{
		OrderID: "HG_EXH1", ProductID: "p2", ProductName: "开号", ProductType: ProductTypePlanNew,
		EmbyUserName: "newbie", AmountCents: 2000, OriginalAmountCents: 2000,
		EntitlementSnapshotJSON: `{"product_type":"plan_new","duration_days":30,"library_scope":"all"}`,
		ProvisioningPayloadEnc:  enc,
		Currency:                "CNY", Provider: "xorpay", PayType: "alipay", ProviderOrderID: "aoid_exh1",
		PayStatus: PayStatusPaid, GrantStatus: GrantStatusFailed, GrantAttempts: MaxAutoGrantAttempts - 1, QueryTokenHash: "hash_exh1",
		ExpiresAt: now.Add(time.Hour), CreatedAt: now.Add(-3 * time.Hour), UpdatedAt: now.Add(-2 * time.Hour),
	}).Error; err != nil {
		t.Fatalf("seed exhausted order: %v", err)
	}
	_ = db.Model(&database.PaymentOrder{}).Where("order_id = ?", "HG_EXH1").
		UpdateColumn("updated_at", now.Add(-2*time.Hour)).Error

	sum := rec.RunOnce(ctx, now)
	if sum.FeeErrors != 1 || sum.GrantsRetried != 1 || sum.GrantsExhausted != 1 {
		t.Fatalf("unexpected reconciler summary: %+v", sum)
	}
	status := rec.Status()
	if status.RunCount != 1 || status.LastRunAt == nil {
		t.Fatalf("unexpected reconciler status: %+v", status)
	}
	hasFee, hasExhausted := false, false
	for _, a := range alerts {
		if a == "payment.fee_error" {
			hasFee = true
		}
		if a == "payment.grant_exhausted" {
			hasExhausted = true
		}
	}
	if !hasFee || !hasExhausted {
		t.Fatalf("expected fee_error & grant_exhausted alerts, got %v", alerts)
	}
}

func TestCheckUsernameAvailableBlocksAllKnownDuplicates(t *testing.T) {
	db := openTestPaymentDB(t)
	ctx := context.Background()
	now := time.Now()

	mockEmby := newMockEmbyClient()
	mockEmby.users["u-emby-1"] = emby.User{ID: "u-emby-1", Name: "EmbyExisting"}

	// Seed a local-only account record (not present in Emby live list) to verify local DB check.
	if err := db.Create(&database.EmbyUserAccount{
		EmbyUserID:   "u-local-1",
		EmbyUserName: "LocalKnown",
		Enabled:      true,
	}).Error; err != nil {
		t.Fatalf("seed local account: %v", err)
	}

	// Seed an active unpaid plan_new order and an in-flight paid/pending plan_new order.
	if err := db.Create(&database.PaymentOrder{
		OrderID: "HG_DUP_UNPAID", ProductID: "p_new", ProductName: "开号", ProductType: ProductTypePlanNew,
		EmbyUserName: "PendingNewbie", AmountCents: 2000, OriginalAmountCents: 2000,
		Currency: "CNY", Provider: "xorpay", PayType: "alipay", PayStatus: PayStatusUnpaid,
		GrantStatus: GrantStatusNone, QueryTokenHash: "h_unpaid", ExpiresAt: now.Add(30 * time.Minute),
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed unpaid plan_new: %v", err)
	}
	if err := db.Create(&database.PaymentOrder{
		OrderID: "HG_DUP_GRANTING", ProductID: "p_new", ProductName: "开号", ProductType: ProductTypePlanNew,
		EmbyUserName: "InFlightUser", AmountCents: 2000, OriginalAmountCents: 2000,
		Currency: "CNY", Provider: "xorpay", PayType: "alipay", PayStatus: PayStatusPaid,
		GrantStatus: GrantStatusPending, QueryTokenHash: "h_granting", ExpiresAt: now.Add(-time.Minute),
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed granting plan_new: %v", err)
	}

	reserved := []string{"admin"}

	cases := []struct {
		name           string
		username       string
		excludeOrderID string
		wantErr        error
	}{
		{"reserved admin case-insensitive", "Admin", "", ErrUsernameAlreadyExists},
		{"emby server live user case-insensitive", "embyexisting", "", ErrUsernameAlreadyExists},
		{"local emby_user_accounts case-insensitive", "localknown", "", ErrUsernameAlreadyExists},
		{"active unpaid plan_new order", "pendingnewbie", "", ErrUsernameAlreadyExists},
		{"in-flight granting plan_new order", "inflightuser", "", ErrUsernameAlreadyExists},
		{"in-flight order excluded for self fulfillment", "inflightuser", "HG_DUP_GRANTING", nil},
		{"brand new unused username", "FreshUser_42", "", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckUsernameAvailable(ctx, mockEmby, db, CheckUsernameOptions{
				Username:       tc.username,
				ExcludeOrderID: tc.excludeOrderID,
				ReservedNames:  reserved,
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("CheckUsernameAvailable(%q) = %v, want %v", tc.username, err, tc.wantErr)
			}
		})
	}

	// ProvisionEmbyUser itself must also refuse duplicates before invoking client.CreateUser.
	if _, err := ProvisionEmbyUser(ctx, mockEmby, db, database.NewEmbyUserAccountStore(), database.NewEmbyUserGroupStore(), ProvisionUserOptions{
		Username:      "localknown",
		Password:      "Secret123",
		LibraryScope:  "all",
		ValidDays:     30,
		ReservedNames: reserved,
	}); !errors.Is(err, ErrUsernameAlreadyExists) {
		t.Fatalf("expected ProvisionEmbyUser to reject duplicate local account, got %v", err)
	}
}

func TestReconcileReportAndStatsEmptyDBSerializeNonNullArrays(t *testing.T) {
	db := openTestPaymentDB(t)
	st := NewStore(db)
	ctx := context.Background()

	report, err := st.BuildReconciliationReport(ctx, 7, time.Now())
	if err != nil {
		t.Fatalf("BuildReconciliationReport: %v", err)
	}
	rawReport, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("json.Marshal report: %v", err)
	}
	for _, needle := range []string{
		`"stock_drifts":[]`,
		`"failed_grants":[]`,
		`"stuck_grants":[]`,
		`"late_payments":[]`,
		`"refund_issues":[]`,
	} {
		if !strings.Contains(string(rawReport), needle) {
			t.Fatalf("expected %s in empty reconciliation report JSON, got %s", needle, string(rawReport))
		}
	}

	stats, err := st.Stats(ctx, 7)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	rawStats, err := json.Marshal(stats)
	if err != nil {
		t.Fatalf("json.Marshal stats: %v", err)
	}
	for _, needle := range []string{`"by_product":[]`, `"by_type":[]`} {
		if !strings.Contains(string(rawStats), needle) {
			t.Fatalf("expected %s in empty payment stats JSON, got %s", needle, string(rawStats))
		}
	}
}
