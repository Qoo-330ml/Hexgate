package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/economy"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/payment"
)

type stubEconomyEmby struct {
	mu       sync.Mutex
	users    map[string]string // username -> id
	disabled map[string]bool
}

func (s *stubEconomyEmby) AuthenticateByName(_ context.Context, username, password string) (*emby.AuthenticatedUser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if password != "goodpass" {
		return nil, errors.New("bad password")
	}
	id, ok := s.users[username]
	if !ok {
		return nil, errors.New("not found")
	}
	if s.disabled[id] {
		return nil, errors.New("user disabled")
	}
	return &emby.AuthenticatedUser{ID: id, Name: username}, nil
}
func (s *stubEconomyEmby) Users(_ context.Context) ([]emby.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]emby.User, 0, len(s.users))
	for name, id := range s.users {
		out = append(out, emby.User{ID: id, Name: name})
	}
	return out, nil
}
func (s *stubEconomyEmby) CreateUser(_ context.Context, username, _ string) (*emby.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := "emby-" + username
	s.users[username] = id
	return &emby.User{ID: id, Name: username}, nil
}
func (s *stubEconomyEmby) SetUserLibraryPolicy(_ context.Context, _ string, _ bool, _ []string) error {
	return nil
}
func (s *stubEconomyEmby) SetUserDisabled(_ context.Context, userID string, disabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.disabled[userID] = disabled
	return nil
}
func (s *stubEconomyEmby) DeleteUser(_ context.Context, _ string) error { return nil }

func TestPointsAndMyPortalEndToEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)

	prevCfgPath := configPath
	prevStore := store
	prevMyEmbyOverride := myPortalEmbyClientOverride
	paymentServiceMu.Lock()
	prevPaySvc := paymentService
	prevPayRec := paymentReconciler
	paymentServiceMu.Unlock()
	economyServiceMu.Lock()
	prevEconSvc := economyService
	prevEconWorker := economyGraceWorker
	economyServiceMu.Unlock()

	t.Cleanup(func() {
		configPath = prevCfgPath
		store = prevStore
		myPortalEmbyClientOverride = prevMyEmbyOverride
		paymentServiceMu.Lock()
		paymentService = prevPaySvc
		paymentReconciler = prevPayRec
		paymentServiceMu.Unlock()
		economyServiceMu.Lock()
		economyService = prevEconSvc
		economyGraceWorker = prevEconWorker
		economyServiceMu.Unlock()
	})

	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.yaml")
	dbPath := filepath.Join(tmp, "hexgate_points.db")

	const aid = "77777"
	const secret = "xorpay_points_secret"

	xpMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/pay/"+aid:
			_, _ = w.Write([]byte(`{"status":"ok","aoid":"aoid_pts_1","expire_in":1800,"info":{"qr":"https://qr.alipay.com/pts1"}}`))
		default:
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}
	}))
	t.Cleanup(xpMock.Close)

	cfg := &gcfg.Config{}
	cfg.Admin.User = "admin"
	cfg.Admin.Password = "adminpass"
	cfg.Emby.URL = "http://emby.local:8096"
	cfg.Emby.APIKey = "emby-key"
	cfg.Payment = gcfg.PaymentConfig{
		Enabled:       true,
		Provider:      "xorpay",
		RefundEnabled: true,
		XorPay: gcfg.PaymentXorPayConfig{
			AID:           aid,
			AppSecret:     secret,
			PayType:       "alipay",
			APIBase:       xpMock.URL,
			NotifyBaseURL: "https://pay.hexgate.test",
		},
	}
	if err := gcfg.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	configPath = cfgPath

	st, err := database.InitStore(database.Config{DBPath: dbPath}, nil)
	if err != nil {
		t.Fatalf("InitStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	store = st

	xpSigner := payment.NewXorPayProvider(payment.XorPayConfig{AID: aid, AppSecret: secret, APIBase: xpMock.URL}, xpMock.Client())

	fakeEmby := &stubEconomyEmby{
		users: map[string]string{
			"alice": "emby-alice",
			"bob":   "emby-bob",
		},
		disabled: map[string]bool{},
	}
	myPortalEmbyClientOverride = func() payment.EmbyClient { return fakeEmby }

	econSvc := economy.NewService(economy.ServiceDeps{
		DB:           st.DB,
		AccountStore: st.EmbyUserAccounts,
		GroupStore:   st.EmbyUserGroups,
		InviteStore:  st.EmbyInvites,
		EmbyClientFn: func() economy.EmbyClient { return fakeEmby },
	})
	economyServiceMu.Lock()
	economyService = econSvc
	economyGraceWorker = economy.NewGraceWorker(econSvc, time.Hour)
	economyServiceMu.Unlock()

	payStore := payment.NewStore(st.DB)
	key, _ := payment.DeriveProvisioningKey([]byte("points-test-key"))
	econAdapter := &paymentEconomyAdapter{}
	grantSvc := payment.NewGrantService(payment.GrantServiceDeps{
		Store:             payStore,
		AccountStore:      st.EmbyUserAccounts,
		GroupStore:        st.EmbyUserGroups,
		EmbyClientFn:      func() payment.EmbyClient { return fakeEmby },
		ProvisionKey:      key,
		Economy:           econAdapter,
		OnUserProvisioned: savePortalPassHash,
	})
	paySvc := payment.NewService(resolvePaymentRuntimeConfig(cfg), payment.ServiceDeps{
		Store:          payStore,
		AccountStore:   st.EmbyUserAccounts,
		GroupStore:     st.EmbyUserGroups,
		Grant:          grantSvc,
		Economy:        econAdapter,
		EmbyClientFn:   func() payment.EmbyClient { return fakeEmby },
		FallbackAuthFn: fallbackGraceBannedAuth,
		OnAuthSuccess:  savePortalPassHash,
		ProvisionKey:   key,
		SyncFulfill:    true,
	})
	paymentServiceMu.Lock()
	paymentService = paySvc
	paymentReconciler = payment.NewReconciler(paySvc)
	paymentServiceMu.Unlock()

	// Seed accounts: alice invited bob!
	past := time.Now().AddDate(0, 0, -2)
	_ = st.DB.Create(&database.EmbyUserAccount{
		EmbyUserID:   "emby-alice",
		EmbyUserName: "alice",
		Enabled:      true,
		Granules:     0,
		ExpiresAt:    &past,
	}).Error
	_ = st.DB.Create(&database.EmbyUserAccount{
		EmbyUserID:        "emby-bob",
		EmbyUserName:      "bob",
		Enabled:           true,
		Granules:          100,
		InviterEmbyUserID: "emby-alice",
	}).Error

	r := gin.New()
	registerRoutes(r)

	// Issue admin token.
	adminTok, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, sessionClaims{
		User: "admin",
		Role: roleAdmin,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}).SignedString(jwtSecret)

	reqJSON := func(method, path, token string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 1. Admin seeds shop items & cash products.
	if w := reqJSON(http.MethodPost, "/api/admin/points/items/seed", adminTok, nil); w.Code != http.StatusOK {
		t.Fatalf("seed points items failed: %d %s", w.Code, w.Body.String())
	}
	if w := reqJSON(http.MethodPost, "/api/admin/pay/products/seed", adminTok, nil); w.Code != http.StatusOK {
		t.Fatalf("seed pay products failed: %d %s", w.Code, w.Body.String())
	}

	// 2. Alice logs into /my (captures PortalPassHash) & checks in.
	wLogin := reqJSON(http.MethodPost, "/api/public/my/login", "", map[string]string{
		"username": "alice", "password": "goodpass",
	})
	if wLogin.Code != http.StatusOK {
		t.Fatalf("alice login failed: %d %s", wLogin.Code, wLogin.Body.String())
	}
	var loginResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(wLogin.Body.Bytes(), &loginResp)
	aliceTok := loginResp.Token

	// 3. Strict JWT isolation check:
	//  - Admin token rejected on /api/my/me (401)
	//  - User token rejected on /api/admin/points/stats (403)
	if w := reqJSON(http.MethodGet, "/api/my/me", adminTok, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("admin token must NOT access /api/my/me, got %d", w.Code)
	}
	if w := reqJSON(http.MethodGet, "/api/admin/points/stats", aliceTok, nil); w.Code != http.StatusForbidden {
		t.Fatalf("user token must NOT access /api/admin/points/stats, got %d", w.Code)
	}

	// 3.5 Verify /api/my/* always serializes empty slices as [] (never JSON null) so /my never crashes on render.
	assertJSONArray := func(endpoint, field string, raw json.RawMessage) {
		t.Helper()
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" || trimmed == "null" || !strings.HasPrefix(trimmed, "[") {
			t.Fatalf("%s field %q must be JSON array, got %q", endpoint, field, trimmed)
		}
	}
	wMe := reqJSON(http.MethodGet, "/api/my/me", aliceTok, nil)
	if wMe.Code != http.StatusOK {
		t.Fatalf("alice /api/my/me failed: %d %s", wMe.Code, wMe.Body.String())
	}
	var meEnv struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(wMe.Body.Bytes(), &meEnv); err != nil {
		t.Fatalf("unmarshal /api/my/me: %v", err)
	}
	assertJSONArray("/api/my/me", "groups", meEnv.Data["groups"])
	assertJSONArray("/api/my/me", "active_perks", meEnv.Data["active_perks"])
	var calObj map[string]json.RawMessage
	if err := json.Unmarshal(meEnv.Data["checkin_calendar"], &calObj); err != nil {
		t.Fatalf("unmarshal checkin_calendar: %v", err)
	}
	assertJSONArray("/api/my/me", "checkin_calendar.days", calObj["days"])

	for _, ep := range []string{"/api/my/shop", "/api/my/transactions", "/api/my/invites", "/api/my/coupons/mine"} {
		w := reqJSON(http.MethodGet, ep, aliceTok, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s failed: %d %s", ep, w.Code, w.Body.String())
		}
		var env map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal %s: %v", ep, err)
		}
		assertJSONArray(ep, "data", env["data"])
	}
	wOrders := reqJSON(http.MethodGet, "/api/my/orders", aliceTok, nil)
	if wOrders.Code != http.StatusOK {
		t.Fatalf("/api/my/orders failed: %d %s", wOrders.Code, wOrders.Body.String())
	}
	var ordersEnv map[string]json.RawMessage
	if err := json.Unmarshal(wOrders.Body.Bytes(), &ordersEnv); err != nil {
		t.Fatalf("unmarshal /api/my/orders: %v", err)
	}
	assertJSONArray("/api/my/orders", "cash_orders", ordersEnv["cash_orders"])
	assertJSONArray("/api/my/orders", "redeem_orders", ordersEnv["redeem_orders"])

	// 4. Alice checks in via /api/my/checkin.
	if w := reqJSON(http.MethodPost, "/api/my/checkin", aliceTok, nil); w.Code != http.StatusOK {
		t.Fatalf("alice checkin failed: %d %s", w.Code, w.Body.String())
	}

	// 5. Trigger grace pass: alice has expired account & < 15 pts -> gets auto-banned!
	if w := reqJSON(http.MethodPost, "/api/admin/points/grace/run", adminTok, nil); w.Code != http.StatusOK {
		t.Fatalf("grace run failed: %d %s", w.Code, w.Body.String())
	}
	if !fakeEmby.disabled["emby-alice"] {
		t.Fatalf("expected alice to be auto-disabled by grace run")
	}

	// 6. Even though Emby now rejects AuthenticateByName for disabled alice,
	//    alice CAN STILL log into /api/public/my/login via fallback hash!
	wFallback := reqJSON(http.MethodPost, "/api/public/my/login", "", map[string]string{
		"username": "alice", "password": "goodpass",
	})
	if wFallback.Code != http.StatusOK {
		t.Fatalf("grace-banned alice fallback login failed: %d %s", wFallback.Code, wFallback.Body.String())
	}

	// Admin airdrops 200 pts to alice -> alice self-unbans via /api/my/unban!
	if w := reqJSON(http.MethodPost, "/api/admin/points/airdrop", adminTok, map[string]any{
		"scope": "single", "emby_user_id": "emby-alice", "amount": 200, "note": "解封助力",
	}); w.Code != http.StatusOK {
		t.Fatalf("airdrop failed: %d %s", w.Code, w.Body.String())
	}
	if w := reqJSON(http.MethodPost, "/api/my/unban", aliceTok, nil); w.Code != http.StatusOK {
		t.Fatalf("alice self-unban failed: %d %s", w.Code, w.Body.String())
	}
	if fakeEmby.disabled["emby-alice"] {
		t.Fatalf("expected alice to be re-enabled after self-unban")
	}

	// 7. Bob (invited by alice) buys month_30 (¥15.00 = 1500 cents) with 50 pts requested:
	//    25% cap = 375 cents -> snapped to 37 pts = 370 cents discount -> ¥11.30 (1130 cents) cash.
	wPreview := reqJSON(http.MethodPost, "/api/public/pay/preview-discount", "", map[string]any{
		"product_id": "month_30",
		"username":   "bob",
		"password":   "goodpass",
		"use_points": 50,
	})
	if wPreview.Code != http.StatusOK {
		t.Fatalf("preview discount failed: %d %s", wPreview.Code, wPreview.Body.String())
	}
	wOrd := reqJSON(http.MethodPost, "/api/public/pay/orders", "", map[string]any{
		"product_id": "month_30",
		"username":   "bob",
		"password":   "goodpass",
		"use_points": 50,
	})
	if wOrd.Code != http.StatusOK {
		t.Fatalf("create discounted order failed: %d %s", wOrd.Code, wOrd.Body.String())
	}
	var ordResp struct {
		Data struct {
			OrderID             string `json:"order_id"`
			AmountCents         int64  `json:"amount_cents"`
			PointsUsed          int64  `json:"points_used"`
			PointsDiscountCents int64  `json:"points_discount_cents"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wOrd.Body.Bytes(), &ordResp)
	if ordResp.Data.PointsUsed != 37 || ordResp.Data.PointsDiscountCents != 370 || ordResp.Data.AmountCents != 1130 {
		t.Fatalf("unexpected discounted order: %+v", ordResp.Data)
	}

	// Simulate XorPay paid callback for ¥11.30 -> bob gets cashback (+5) and alice gets 10% invite first-pay rebate (+11)!
	payTime := time.Now().Format("2006-01-02 15:04:05")
	sign := xpSigner.SignNotify("aoid_pts_1", ordResp.Data.OrderID, "11.30", payTime)
	form := url.Values{
		"aoid":      {"aoid_pts_1"},
		"order_id":  {ordResp.Data.OrderID},
		"pay_price": {"11.30"},
		"pay_time":  {payTime},
		"sign":      {sign},
	}
	cbReq := httptest.NewRequest(http.MethodPost, "/api/public/pay/callback/xorpay", strings.NewReader(form.Encode()))
	cbReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	cbW := httptest.NewRecorder()
	r.ServeHTTP(cbW, cbReq)
	if cbW.Code != http.StatusOK {
		t.Fatalf("callback failed: %d %s", cbW.Code, cbW.Body.String())
	}

	// Verify bob got cashback (+5 on top of remaining 63 = 68) and alice got invite rebate (+11).
	bobBal, _ := econSvc.GetUserBalance(context.Background(), "emby-bob")
	if bobBal != 68 {
		t.Fatalf("expected bob balance 68 (100 - 37 hold + 5 cashback), got %d", bobBal)
	}
	var rebateCnt int64
	_ = st.DB.Model(&database.WalletTransaction{}).
		Where("emby_user_id = ? AND type = ? AND amount_granules = ?", "emby-alice", economy.TxTypeInviteRebate, 11).
		Count(&rebateCnt).Error
	if rebateCnt != 1 {
		t.Fatalf("expected alice to receive 11-pt invite first-pay rebate, count=%d", rebateCnt)
	}

	// Verify a newly provisioned account (via /pay plan_new or invite register) immediately caches
	// portal_pass_hash so it can still sign into /my via fallbackGraceBannedAuth if later grace-banned.
	provRes, err := payment.ProvisionEmbyUser(context.Background(), fakeEmby, st.DB, st.EmbyUserAccounts, st.EmbyUserGroups, payment.ProvisionUserOptions{
		Username:          "charlie_new",
		Password:          "InitPass999",
		LibraryScope:      "all",
		ValidDays:         30,
		OnUserProvisioned: savePortalPassHash,
	})
	if err != nil {
		t.Fatalf("ProvisionEmbyUser failed: %v", err)
	}
	var charlieAcct database.EmbyUserAccount
	if err := st.DB.Where("emby_user_id = ?", provRes.UserID).First(&charlieAcct).Error; err != nil {
		t.Fatalf("load provisioned account: %v", err)
	}
	if strings.TrimSpace(charlieAcct.PortalPassHash) == "" {
		t.Fatalf("expected portal_pass_hash to be populated upon provisioning")
	}
	// Simulate grace-exhausted ban without charlie ever having logged into /my beforehand.
	_ = st.DB.Create(&database.EmbyUserBanState{
		EmbyUserID:   provRes.UserID,
		EmbyUserName: provRes.Username,
		Active:       true,
		Reason:       economy.BanReasonExpiredGrace,
	}).Error
	if uid, uname, ok := fallbackGraceBannedAuth(context.Background(), "charlie_new", "InitPass999"); !ok || uid != provRes.UserID || uname != "charlie_new" {
		t.Fatalf("expected fallbackGraceBannedAuth to succeed for newly provisioned grace-banned user, got ok=%v uid=%s uname=%s", ok, uid, uname)
	}
	if _, _, ok := fallbackGraceBannedAuth(context.Background(), "charlie_new", "WrongPass"); ok {
		t.Fatalf("expected fallbackGraceBannedAuth to reject wrong password")
	}
}
