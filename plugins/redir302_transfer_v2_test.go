package plugins

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestRebuildDriversCompilesTransferV2GroupsAndPolicies(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "hexgate.db")
	st, err := database.InitStore(database.Config{DBPath: dbPath}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	defer st.Close()

	// Seed 3 Emby user groups:
	// - grp_direct: u_direct_grp
	// - grp_family: u_alice, u_bob
	// - grp_friends: u_bob, u_charlie
	if _, err := st.EmbyUserGroups.Create(st.DB, "grp_direct", "直连组"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EmbyUserGroups.Create(st.DB, "grp_family", "家人组"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EmbyUserGroups.Create(st.DB, "grp_friends", "朋友组"); err != nil {
		t.Fatal(err)
	}
	_ = st.EmbyUserGroups.AddMember(st.DB, "grp_direct", "u_direct_grp")
	_ = st.EmbyUserGroups.AddMember(st.DB, "grp_family", "u_alice")
	_ = st.EmbyUserGroups.AddMember(st.DB, "grp_family", "u_bob")
	_ = st.EmbyUserGroups.AddMember(st.DB, "grp_friends", "u_bob")
	_ = st.EmbyUserGroups.AddMember(st.DB, "grp_friends", "u_charlie")

	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := &gcfg.Config{
		Cookies: gcfg.CookiesConfig{
			TransferMode:           "on",
			InstantTransferDir:     "/Hexgate",
			TransferFallbackPolicy: gcfg.TransferFallbackMain,
			GroupFallbackPolicies: map[string]string{
				"grp_friends": gcfg.TransferFallbackStrictNoMain,
				"grp_family":  gcfg.TransferFallbackMain,
			},
			DirectMainEmbyUsers:  []gcfg.BoundEmbyUser{{ID: "u_admin", Name: "Admin"}},
			DirectMainEmbyGroups: []gcfg.BoundEmbyGroup{{ID: "grp_direct", Name: "直连组"}},
			MainCookies: []gcfg.CookieEntry{
				{Name: "主号", Enabled: true, Cookie: "UID=1000_A1_1;CID=m1;SEID=ms1"},
			},
			GuestCookies: []gcfg.CookieEntry{
				{
					// P1 personal (u_alice) + P2 group bound (grp_family)
					Name:            "家人专属VIP",
					Enabled:         true,
					Cookie:          "UID=2001_A1_1;CID=g1;SEID=gs1",
					BoundEmbyUsers:  []gcfg.BoundEmbyUser{{ID: "u_alice", Name: "Alice"}},
					BoundEmbyGroups: []gcfg.BoundEmbyGroup{{ID: "grp_family", Name: "家人组"}},
				},
				{
					// P3a group-scoped public pool (grp_friends) -> must have role=personal, NOT guest
					Name:               "朋友公共池VIP",
					Enabled:            true,
					Cookie:             "UID=2002_A1_1;CID=g2;SEID=gs2",
					LoadBalanceEnabled: true,
					PublicPoolScope:    "groups",
					PublicPoolGroups:   []gcfg.BoundEmbyGroup{{ID: "grp_friends", Name: "朋友组"}},
				},
				{
					// P3b all-users public pool -> role=guest
					Name:               "全员公共池VIP",
					Enabled:            true,
					Cookie:             "UID=2003_A1_1;CID=g3;SEID=gs3",
					LoadBalanceEnabled: true,
					PublicPoolScope:    "all",
				},
			},
		},
	}
	if err := gcfg.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	r := &Redir302{
		ConfigFile: cfgPath,
		store:      st,
		logger:     zap.NewNop(),
	}
	r.rebuildDriversFromConfig(cfg)

	if r.poolCfg == nil {
		t.Fatal("poolCfg must not be nil")
	}

	// Verify roles: 1 main + 2 personal (家人专属VIP, 朋友公共池VIP) + 1 guest (全员公共池VIP)
	roleByID := make(map[string]string)
	for _, inst := range r.poolCfg.Instances {
		role, _ := inst.Extra["role"].(string)
		roleByID[inst.ID] = role
	}
	if len(r.poolCfg.Instances) != 4 {
		t.Fatalf("expected 4 pool instances, got %d: %+v", len(r.poolCfg.Instances), r.poolCfg.Instances)
	}
	if roleByID["legacy-personal-0-家人专属VIP"] != "personal" {
		t.Fatalf("expected legacy-personal-0-家人专属VIP role=personal, got %+v", roleByID)
	}
	if roleByID["legacy-personal-1-朋友公共池VIP"] != "personal" {
		t.Fatalf("expected legacy-personal-1-朋友公共池VIP role=personal (P3a only), got %+v", roleByID)
	}
	if roleByID["legacy-guest-2-全员公共池VIP"] != "guest" {
		t.Fatalf("expected legacy-guest-2-全员公共池VIP role=guest (P3b all), got %+v", roleByID)
	}

	// Verify P0 DirectMainUserKeys contains both direct user & direct group member
	if !slices.Contains(r.poolCfg.DirectMainUserKeys, opaqueUserKey("u_admin")) ||
		!slices.Contains(r.poolCfg.DirectMainUserKeys, opaqueUserKey("u_direct_grp")) {
		t.Fatalf("unexpected DirectMainUserKeys: %v", r.poolCfg.DirectMainUserKeys)
	}

	// Verify P1 UserKeyGroups (u_alice -> 家人专属VIP)
	if got := r.poolCfg.UserKeyGroups[opaqueUserKey("u_alice")]; !slices.Contains(got, "legacy-personal-0-家人专属VIP") {
		t.Fatalf("expected P1 personal binding for u_alice, got %v", got)
	}

	// Verify P2 UserKeyGroupGuests (u_alice & u_bob -> 家人专属VIP)
	for _, uid := range []string{"u_alice", "u_bob"} {
		if got := r.poolCfg.UserKeyGroupGuests[opaqueUserKey(uid)]; !slices.Contains(got, "legacy-personal-0-家人专属VIP") {
			t.Fatalf("expected P2 group binding for %s, got %v", uid, got)
		}
	}

	// Verify P3a UserKeyPublicGuests (u_bob & u_charlie -> 朋友公共池VIP; u_alice NOT included)
	for _, uid := range []string{"u_bob", "u_charlie"} {
		if got := r.poolCfg.UserKeyPublicGuests[opaqueUserKey(uid)]; !slices.Contains(got, "legacy-personal-1-朋友公共池VIP") {
			t.Fatalf("expected P3a group public pool for %s, got %v", uid, got)
		}
	}
	if got := r.poolCfg.UserKeyPublicGuests[opaqueUserKey("u_alice")]; len(got) != 0 {
		t.Fatalf("u_alice should not be in grp_friends P3a pool, got %v", got)
	}

	// Verify P4 fallback policies:
	// - u_charlie (only grp_friends) -> strict_no_main
	// - u_bob (both grp_friends & grp_family) -> fallback_main wins
	if r.poolCfg.TransferFallbackPolicy != gcfg.TransferFallbackMain {
		t.Fatalf("unexpected global fallback policy: %q", r.poolCfg.TransferFallbackPolicy)
	}
	if got := r.poolCfg.UserKeyFallbackPolicy[opaqueUserKey("u_charlie")]; got != gcfg.TransferFallbackStrictNoMain {
		t.Fatalf("expected strict_no_main for u_charlie, got %q", got)
	}
	if got := r.poolCfg.UserKeyFallbackPolicy[opaqueUserKey("u_bob")]; got != gcfg.TransferFallbackMain {
		t.Fatalf("expected fallback_main to win for multi-group user u_bob, got %q", got)
	}

	// Test /admin/pool/reload hot-reloads newly added group members without config file modification!
	if err := st.EmbyUserGroups.AddMember(st.DB, "grp_friends", "u_dave"); err != nil {
		t.Fatal(err)
	}
	// External IP must be rejected with 403
	extReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:2083/admin/pool/reload", nil)
	extReq.RemoteAddr = "203.0.113.10:5555"
	extRec := httptest.NewRecorder()
	if err := r.ServeHTTP(extRec, extReq, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error {
		t.Fatal("next must not be called")
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if extRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for external /admin/pool/reload, got %d", extRec.Code)
	}

	// Direct loopback POST triggers forced reload and picks up u_dave in grp_friends immediately
	okReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:2083/admin/pool/reload", nil)
	okReq.RemoteAddr = "127.0.0.1:5555"
	okRec := httptest.NewRecorder()
	if err := r.ServeHTTP(okRec, okReq, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error {
		t.Fatal("next must not be called")
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for loopback POST /admin/pool/reload, got %d: %s", okRec.Code, okRec.Body.String())
	}
	if got := r.poolCfg.UserKeyPublicGuests[opaqueUserKey("u_dave")]; !slices.Contains(got, "legacy-personal-1-朋友公共池VIP") {
		t.Fatalf("expected /admin/pool/reload to compile newly added grp_friends member u_dave, got %v", got)
	}
}
