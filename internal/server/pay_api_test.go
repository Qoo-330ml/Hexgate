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
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/payment"
)

type stubServerEmby struct {
	users map[string]string // username -> userID
}

func (s *stubServerEmby) AuthenticateByName(_ context.Context, username, password string) (*emby.AuthenticatedUser, error) {
	if password != "goodpass" {
		return nil, errors.New("bad password")
	}
	if id, ok := s.users[username]; ok {
		return &emby.AuthenticatedUser{ID: id, Name: username}, nil
	}
	return nil, errors.New("not found")
}
func (s *stubServerEmby) Users(_ context.Context) ([]emby.User, error) {
	out := make([]emby.User, 0, len(s.users))
	for name, id := range s.users {
		out = append(out, emby.User{ID: id, Name: name})
	}
	return out, nil
}
func (s *stubServerEmby) CreateUser(_ context.Context, username, _ string) (*emby.User, error) {
	id := "new-" + username
	s.users[username] = id
	return &emby.User{ID: id, Name: username}, nil
}
func (s *stubServerEmby) SetUserLibraryPolicy(_ context.Context, _ string, _ bool, _ []string) error {
	return nil
}
func (s *stubServerEmby) SetUserDisabled(_ context.Context, _ string, _ bool) error { return nil }
func (s *stubServerEmby) DeleteUser(_ context.Context, _ string) error              { return nil }

func setupPaymentHTTPTestEnv(t *testing.T) (*gin.Engine, string, *payment.XorPayProvider) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	prevCfgPath := configPath
	prevStore := store
	paymentServiceMu.Lock()
	prevPaySvc := paymentService
	prevPayRec := paymentReconciler
	paymentServiceMu.Unlock()

	t.Cleanup(func() {
		configPath = prevCfgPath
		store = prevStore
		paymentServiceMu.Lock()
		paymentService = prevPaySvc
		paymentReconciler = prevPayRec
		paymentServiceMu.Unlock()
	})

	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.yaml")
	dbPath := filepath.Join(tmp, "hexgate.db")

	const aid = "99999"
	const secret = "xorpay_live_secret_123"

	// Mock upstream XorPay HTTP server.
	xpMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/pay/"+aid:
			_, _ = w.Write([]byte(`{"status":"ok","aoid":"aoid_http_1","expire_in":1800,"info":{"qr":"https://qr.alipay.com/http1"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/query2/"+aid:
			_, _ = w.Write([]byte(`{"status":"not_exist"}`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/refund/"):
			_, _ = w.Write([]byte(`{"status":"ok","message":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(xpMock.Close)

	cfg := &gcfg.Config{}
	cfg.Admin.User = "admin"
	cfg.Admin.Password = "adminpass"
	cfg.Emby.URL = "http://emby.local:8096"
	cfg.Emby.APIKey = "emby-key"
	cfg.Payment = gcfg.PaymentConfig{
		Enabled:        true,
		Provider:       "xorpay",
		SupportContact: "TG: @hexgate_support",
		RefundEnabled:  true,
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
		t.Fatalf("init store: %v", err)
	}
	store = st
	t.Cleanup(func() { _ = st.Close() })

	key, _ := payment.DeriveProvisioningKey([]byte("http-test-secret"))
	embyStub := &stubServerEmby{users: map[string]string{"alex": "emby-alex"}}
	xpSigner := payment.NewXorPayProvider(payment.XorPayConfig{AID: aid, AppSecret: secret, APIBase: xpMock.URL}, xpMock.Client())

	payStore := payment.NewStore(st.DB)
	svc := payment.NewService(resolvePaymentRuntimeConfig(cfg), payment.ServiceDeps{
		Store:        payStore,
		AccountStore: st.EmbyUserAccounts,
		GroupStore:   st.EmbyUserGroups,
		ProviderFn: func(pcfg gcfg.PaymentConfig) payment.Provider {
			return payment.NewXorPayProvider(payment.XorPayConfig{
				AID: pcfg.XorPay.AID, AppSecret: pcfg.XorPay.AppSecret, PayType: pcfg.XorPay.EffectivePayType(), APIBase: pcfg.XorPay.EffectiveAPIBase(),
			}, xpMock.Client())
		},
		EmbyClientFn: func() payment.EmbyClient { return embyStub },
		ProvisionKey: key,
		SyncFulfill:  true,
	})
	paymentServiceMu.Lock()
	paymentService = svc
	paymentReconciler = payment.NewReconciler(svc)
	paymentServiceMu.Unlock()
	t.Cleanup(func() {
		paymentServiceMu.Lock()
		paymentService = nil
		paymentReconciler = nil
		paymentServiceMu.Unlock()
	})

	r := gin.New()
	registerPublicAPIRoutes(r)
	registerProtectedAPIRoutes(r.Group("/api"))

	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, sessionClaims{
		User: "admin",
		Role: roleAdmin,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	adminToken, err := tok.SignedString(jwtSecret)
	if err != nil {
		t.Fatalf("sign admin jwt: %v", err)
	}
	return r, adminToken, xpSigner
}

func TestPaymentHTTPFlowEndToEnd(t *testing.T) {
	r, adminToken, xpSigner := setupPaymentHTTPTestEnv(t)

	doJSON := func(method, path, token string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. Admin routes reject unauthenticated requests.
	if rec := doJSON(http.MethodGet, "/api/admin/pay/products", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on admin products without token, got %d", rec.Code)
	}

	// 2. Admin seeds default products.
	recSeed := doJSON(http.MethodPost, "/api/admin/pay/products/seed", adminToken, nil)
	if recSeed.Code != http.StatusOK {
		t.Fatalf("seed products failed: %d %s", recSeed.Code, recSeed.Body.String())
	}

	// 3. Public product listing requires no auth and hides provider branding.
	recPub := doJSON(http.MethodGet, "/api/public/pay/products", "", nil)
	if recPub.Code != http.StatusOK {
		t.Fatalf("public products failed: %d %s", recPub.Code, recPub.Body.String())
	}
	if strings.Contains(strings.ToLower(recPub.Body.String()), "xorpay") {
		t.Fatalf("public products response must not leak provider name")
	}

	// 4. Create order with bad Emby password -> 401.
	recBadAuth := doJSON(http.MethodPost, "/api/public/pay/orders", "", map[string]any{
		"product_id": "month_30", "username": "alex", "password": "wrong",
	})
	if recBadAuth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong Emby password, got %d (%s)", recBadAuth.Code, recBadAuth.Body.String())
	}

	// 5. Create order with tampered client price -> server ignores client price and uses 1500 cents.
	recCreate := doJSON(http.MethodPost, "/api/public/pay/orders", "", map[string]any{
		"product_id": "month_30", "username": "alex", "password": "goodpass", "price_cents": 1,
	})
	if recCreate.Code != http.StatusOK {
		t.Fatalf("create order failed: %d %s", recCreate.Code, recCreate.Body.String())
	}
	var createResp struct {
		Data struct {
			OrderID     string `json:"order_id"`
			QueryToken  string `json:"query_token"`
			AmountCents int64  `json:"amount_cents"`
			Status      string `json:"status"`
			QR          string `json:"qr"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recCreate.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("unmarshal createResp: %v", err)
	}
	if createResp.Data.AmountCents != 1500 || createResp.Data.QueryToken == "" || createResp.Data.Status != "pending" {
		t.Fatalf("unexpected createResp: %+v", createResp.Data)
	}

	// 6. Query order with wrong token -> 404.
	if rec := doJSON(http.MethodGet, "/api/public/pay/orders/"+createResp.Data.OrderID+"?token=wrongtoken1234567890", "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for wrong query token, got %d", rec.Code)
	}

	// 7. XorPay callback with invalid signature -> 400.
	badForm := url.Values{
		"aoid":      {"aoid_http_1"},
		"order_id":  {createResp.Data.OrderID},
		"pay_price": {"15.00"},
		"pay_time":  {"2026-12-22 15:05:00"},
		"sign":      {"bad_sign"},
	}
	reqBadCB := httptest.NewRequest(http.MethodPost, "/api/public/pay/callback/xorpay", strings.NewReader(badForm.Encode()))
	reqBadCB.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recBadCB := httptest.NewRecorder()
	r.ServeHTTP(recBadCB, reqBadCB)
	if recBadCB.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on bad signature callback, got %d", recBadCB.Code)
	}

	// 8. XorPay callback with valid signature but mismatched amount -> 400.
	mismatchForm := url.Values{
		"aoid":      {"aoid_http_1"},
		"order_id":  {createResp.Data.OrderID},
		"pay_price": {"0.01"},
		"pay_time":  {"2026-12-22 15:05:00"},
		"sign":      {xpSigner.SignNotify("aoid_http_1", createResp.Data.OrderID, "0.01", "2026-12-22 15:05:00")},
	}
	reqMis := httptest.NewRequest(http.MethodPost, "/api/public/pay/callback/xorpay", strings.NewReader(mismatchForm.Encode()))
	reqMis.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recMis := httptest.NewRecorder()
	r.ServeHTTP(recMis, reqMis)
	if recMis.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on amount mismatch callback, got %d", recMis.Code)
	}

	// 9. Valid XorPay callback -> 200 ok + fulfilled; duplicate callback -> 200 ok idempotent.
	goodForm := url.Values{
		"aoid":      {"aoid_http_1"},
		"order_id":  {createResp.Data.OrderID},
		"pay_price": {"15.00"},
		"pay_time":  {"2026-12-22 15:05:00"},
		"sign":      {xpSigner.SignNotify("aoid_http_1", createResp.Data.OrderID, "15.00", "2026-12-22 15:05:00")},
	}
	for i := 0; i < 2; i++ {
		reqCB := httptest.NewRequest(http.MethodPost, "/api/public/pay/callback/xorpay", strings.NewReader(goodForm.Encode()))
		reqCB.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		recCB := httptest.NewRecorder()
		r.ServeHTTP(recCB, reqCB)
		if recCB.Code != http.StatusOK || recCB.Body.String() != "ok" {
			t.Fatalf("callback #%d failed: %d %q", i+1, recCB.Code, recCB.Body.String())
		}
	}

	// 10. Public order query with valid token now shows fulfilled.
	recPoll := doJSON(http.MethodGet, "/api/public/pay/orders/"+createResp.Data.OrderID+"?token="+createResp.Data.QueryToken, "", nil)
	if recPoll.Code != http.StatusOK || !strings.Contains(recPoll.Body.String(), `"status":"fulfilled"`) {
		t.Fatalf("expected fulfilled status, got %d %s", recPoll.Code, recPoll.Body.String())
	}

	// 11. Settings masking & secret preservation on PUT /api/admin/pay/settings and GET /api/config.
	recSet := doJSON(http.MethodGet, "/api/admin/pay/settings", adminToken, nil)
	if recSet.Code != http.StatusOK || strings.Contains(recSet.Body.String(), "xorpay_live_secret_123") || !strings.Contains(recSet.Body.String(), `"app_secret_set":true`) {
		t.Fatalf("settings leaked secret or missing app_secret_set: %d %s", recSet.Code, recSet.Body.String())
	}
	recPutSet := doJSON(http.MethodPut, "/api/admin/pay/settings", adminToken, map[string]any{
		"enabled": true, "aid": "99999", "app_secret": "", "support_contact": "TG: @new_support", "refund_enabled": true,
	})
	if recPutSet.Code != http.StatusOK || !strings.Contains(recPutSet.Body.String(), `"app_secret_set":true`) {
		t.Fatalf("put settings with blank secret should preserve secret: %d %s", recPutSet.Code, recPutSet.Body.String())
	}
	recFullCfg := doJSON(http.MethodGet, "/api/config", adminToken, nil)
	if recFullCfg.Code != http.StatusOK || strings.Contains(recFullCfg.Body.String(), "xorpay_live_secret_123") {
		t.Fatalf("GET /api/config must redact payment.xorpay.app_secret")
	}

	// 12. Admin order detail, stats, test connectivity, and refund.
	recDetail := doJSON(http.MethodGet, "/api/admin/pay/orders/"+createResp.Data.OrderID, adminToken, nil)
	if recDetail.Code != http.StatusOK || !strings.Contains(recDetail.Body.String(), `"notify_rejected"`) || !strings.Contains(recDetail.Body.String(), `"grant_succeeded"`) {
		t.Fatalf("admin detail missing expected events: %d %s", recDetail.Code, recDetail.Body.String())
	}
	recTest := doJSON(http.MethodPost, "/api/admin/pay/settings/test", adminToken, nil)
	if recTest.Code != http.StatusOK || !strings.Contains(recTest.Body.String(), `"ok":true`) {
		t.Fatalf("settings test failed: %d %s", recTest.Code, recTest.Body.String())
	}
	recRefund := doJSON(http.MethodPost, "/api/admin/pay/orders/"+createResp.Data.OrderID+"/refund", adminToken, map[string]any{
		"amount_cents": 1500, "reason": "测试退款", "revoke_entitlement": true,
	})
	if recRefund.Code != http.StatusOK || !strings.Contains(recRefund.Body.String(), `"pay_status":"refunded"`) {
		t.Fatalf("admin refund failed: %d %s", recRefund.Code, recRefund.Body.String())
	}
	recStats := doJSON(http.MethodGet, "/api/admin/pay/stats?days=7", adminToken, nil)
	if recStats.Code != http.StatusOK || !strings.Contains(recStats.Body.String(), `"refunded_cents":1500`) {
		t.Fatalf("admin stats failed: %d %s", recStats.Code, recStats.Body.String())
	}

	// 13. M7/M8 reconciliation report, manual run, stock repair, CSV export, and readiness checklist.
	recReport := doJSON(http.MethodGet, "/api/admin/pay/reconcile/report?days=7", adminToken, nil)
	if recReport.Code != http.StatusOK || !strings.Contains(recReport.Body.String(), `"refunded_cents":1500`) || !strings.Contains(recReport.Body.String(), `"reconciler"`) {
		t.Fatalf("reconcile report failed: %d %s", recReport.Code, recReport.Body.String())
	}
	recRun := doJSON(http.MethodPost, "/api/admin/pay/reconcile/run", adminToken, nil)
	if recRun.Code != http.StatusOK || !strings.Contains(recRun.Body.String(), `"run_count"`) {
		t.Fatalf("reconcile run failed: %d %s", recRun.Code, recRun.Body.String())
	}
	recRepair := doJSON(http.MethodPost, "/api/admin/pay/reconcile/repair-stock", adminToken, nil)
	if recRepair.Code != http.StatusOK || !strings.Contains(recRepair.Body.String(), `"repaired_count":0`) {
		t.Fatalf("repair stock failed: %d %s", recRepair.Code, recRepair.Body.String())
	}
	recExport := doJSON(http.MethodGet, "/api/admin/pay/reconcile/export?days=30", adminToken, nil)
	if recExport.Code != http.StatusOK || !strings.Contains(recExport.Header().Get("Content-Type"), "text/csv") ||
		!strings.Contains(recExport.Body.String(), createResp.Data.OrderID) {
		t.Fatalf("reconcile CSV export failed: %d ct=%s body=%s", recExport.Code, recExport.Header().Get("Content-Type"), recExport.Body.String())
	}
	recReady := doJSON(http.MethodGet, "/api/admin/pay/readiness?live=0", adminToken, nil)
	if recReady.Code != http.StatusOK || !strings.Contains(recReady.Body.String(), `"ready_for_live"`) ||
		!strings.Contains(recReady.Body.String(), `"xorpay_credentials"`) {
		t.Fatalf("readiness checklist failed: %d %s", recReady.Code, recReady.Body.String())
	}

	// Verify payment alert dedup cooldown (5 min).
	now := time.Now()
	if !shouldEmitPaymentNotification("test.dedup|title", now) {
		t.Fatalf("expected first alert emission to be allowed")
	}
	if shouldEmitPaymentNotification("test.dedup|title", now.Add(2*time.Minute)) {
		t.Fatalf("expected duplicate alert within 5m to be suppressed")
	}
	if !shouldEmitPaymentNotification("test.dedup|title", now.Add(6*time.Minute)) {
		t.Fatalf("expected alert after 5m cooldown to be allowed")
	}
}
