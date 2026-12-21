package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type solverCallRecord struct {
	Path       string
	PageURL    string
	SiteKey    string
	Action     string
	APIKeyHead string
	ClientKey  string
	TaskType   string
}

type mockSolverState struct {
	mu         sync.Mutex
	mode       string // "sync" | "task" | "task_error"
	apiKey     string
	tokens     map[string]string
	seqTokens  map[string][]string
	calls      map[string]int
	records    []solverCallRecord
	taskAction string
	taskID     string
	polls      int
	pollLimit  int
}

func newMockSolver(t *testing.T, mode string) (*mockSolverState, *httptest.Server) {
	t.Helper()
	st := &mockSolverState{
		mode:      mode,
		tokens:    map[string]string{},
		seqTokens: map[string][]string{},
		calls:     map[string]int{},
		taskID:    "task-001",
		pollLimit: 1,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		action := strings.TrimSpace(turnstileStringValue(body["action"]))
		if task, ok := body["task"].(map[string]any); ok {
			action = strings.TrimSpace(turnstileStringValue(task["action"]))
		}

		switch r.URL.Path {
		case "/solve":
			st.mu.Lock()
			if st.apiKey != "" && r.Header.Get("X-API-Key") != st.apiKey {
				st.mu.Unlock()
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "invalid api key"})
				return
			}
			st.records = append(st.records, solverCallRecord{
				Path:       "/solve",
				PageURL:    turnstileStringValue(body["url"]),
				SiteKey:    turnstileStringValue(body["sitekey"]),
				Action:     action,
				APIKeyHead: r.Header.Get("X-API-Key"),
			})
			if st.mode != "sync" {
				st.mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "solve endpoint not found"})
				return
			}
			st.calls[action]++
			tok := st.nextTokenLocked(action)
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"token": tok})

		case "/createTask":
			st.mu.Lock()
			defer st.mu.Unlock()
			if st.mode == "sync" {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "createTask not found"})
				return
			}
			task, _ := body["task"].(map[string]any)
			st.taskAction = action
			st.records = append(st.records, solverCallRecord{
				Path:      "/createTask",
				PageURL:   turnstileStringValue(task["websiteURL"]),
				SiteKey:   turnstileStringValue(task["websiteKey"]),
				Action:    action,
				TaskType:  turnstileStringValue(task["type"]),
				ClientKey: turnstileStringValue(body["clientKey"]),
			})
			_ = json.NewEncoder(w).Encode(map[string]any{"taskId": st.taskID, "errorId": 0})

		case "/getTaskResult":
			st.mu.Lock()
			defer st.mu.Unlock()
			if st.mode == "task_error" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status":           "error",
					"errorId":          1,
					"errorDescription": "sitekey rejected",
				})
				return
			}
			st.polls++
			if st.polls < st.pollLimit {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "processing"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":   "ready",
				"errorId":  0,
				"solution": map[string]any{"token": st.nextTokenLocked(st.taskAction)},
			})

		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "unknown path"})
		}
	}))
	t.Cleanup(srv.Close)
	return st, srv
}

func (m *mockSolverState) nextTokenLocked(action string) string {
	if seq := m.seqTokens[action]; len(seq) > 0 {
		idx := m.calls[action] - 1
		if idx < 0 {
			idx = 0
		}
		if idx < len(seq) {
			return seq[idx]
		}
		return seq[len(seq)-1]
	}
	if tok := m.tokens[action]; tok != "" {
		return tok
	}
	return "tok-" + action
}

func (m *mockSolverState) snapshotRecords() []solverCallRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]solverCallRecord, len(m.records))
	copy(out, m.records)
	return out
}

func TestTurnstileSolverSyncAndTask(t *testing.T) {
	origInterval := turnstileTaskPollInterval
	turnstileTaskPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { turnstileTaskPollInterval = origInterval })

	// 1. Sync /solve gateway with X-API-Key auth.
	st, srv := newMockSolver(t, "sync")
	st.apiKey = "solver-api-key"
	solver := newTurnstileSolver(srv.URL+"/", "solver-api-key")
	tok, err := solver.Solve(context.Background(), "https://m.dian115.com/login", "site-key-1", "portal_login", 20*time.Second)
	if err != nil {
		t.Fatalf("sync solve failed: %v", err)
	}
	if tok != "tok-portal_login" {
		t.Fatalf("sync token = %q, want tok-portal_login", tok)
	}
	recs := st.snapshotRecords()
	if len(recs) == 0 {
		t.Fatalf("expected /solve call record")
	}
	if recs[0].Path != "/solve" || recs[0].PageURL != "https://m.dian115.com/login" || recs[0].SiteKey != "site-key-1" || recs[0].Action != "portal_login" || recs[0].APIKeyHead != "solver-api-key" {
		t.Fatalf("unexpected /solve record: %+v", recs[0])
	}

	// 2. Task gateway: /solve 404 -> /createTask + /getTaskResult.
	stTask, taskSrv := newMockSolver(t, "task")
	stTask.pollLimit = 2
	solverTask := newTurnstileSolver(taskSrv.URL, "client-key-1")
	tok, err = solverTask.Solve(context.Background(), "https://m.dian115.com/login", "site-key-2", "portal_unlock", 20*time.Second)
	if err != nil {
		t.Fatalf("task solve failed: %v", err)
	}
	if tok != "tok-portal_unlock" {
		t.Fatalf("task token = %q, want tok-portal_unlock", tok)
	}
	recs = stTask.snapshotRecords()
	foundCreate := false
	for _, rec := range recs {
		if rec.Path == "/createTask" {
			foundCreate = true
			if rec.PageURL != "https://m.dian115.com/login" || rec.SiteKey != "site-key-2" || rec.Action != "portal_unlock" || rec.TaskType != turnstileTaskType || rec.ClientKey != "client-key-1" {
				t.Fatalf("unexpected /createTask record: %+v", rec)
			}
		}
	}
	if !foundCreate {
		t.Fatalf("expected /createTask record, got %+v", recs)
	}

	// 3. Task error propagates the gateway error description.
	_, errSrv := newMockSolver(t, "task_error")
	solverErr := newTurnstileSolver(errSrv.URL, "client-key")
	if _, err := solverErr.Solve(context.Background(), "https://m.dian115.com/login", "bad-key", "portal_login", 20*time.Second); err == nil || !strings.Contains(err.Error(), "sitekey rejected") {
		t.Fatalf("expected task error mentioning sitekey rejected, got %v", err)
	}

	// 4. Unconfigured solver errors out clearly.
	if _, err := newTurnstileSolver("", "").Solve(context.Background(), "https://m.dian115.com/login", "k", "portal_login", time.Second); err == nil || !strings.Contains(err.Error(), "未配置") {
		t.Fatalf("expected unconfigured solver error, got %v", err)
	}
}

func TestDian115TurnstileAutoLoginAndTestAction(t *testing.T) {
	mock, portalSrv := newMockPortalServer(t)
	mock.turnstileEnabled = true
	mock.turnstileSiteKey = "site-key-login"
	mock.expectedLoginTok = "tok-portal_login"

	solverState, solverSrv := newMockSolver(t, "sync")
	solverState.apiKey = "solver-key-xyz"

	p := &Dian115Plugin{}
	p.SetStateDir(t.TempDir())
	raw, err := p.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:       "dian115-turnstile",
		Name:     "TurnstileLogin",
		Type:     "dian115",
		BaseURL:  portalSrv.URL,
		Username: "alice@example.com",
		Password: "pass-alice",
		Extra: map[string]any{
			"turnstile_solver_url": solverSrv.URL,
			"turnstile_solver_key": "solver-key-xyz",
		},
	})
	if err != nil {
		t.Fatalf("BuildInstance failed: %v", err)
	}
	inst := raw.(*dian115Instance)
	inst.client.minInterval = 0
	t.Cleanup(func() { _ = inst.Close() })

	if err := inst.LoginCheck(context.Background()); err != nil {
		t.Fatalf("LoginCheck with Turnstile solver failed: %v", err)
	}
	mock.mu.Lock()
	if mock.loginCalls != 1 || len(mock.loginTokens) != 1 || mock.loginTokens[0] != "tok-portal_login" {
		mock.mu.Unlock()
		t.Fatalf("expected 1 login call with turnstile token tok-portal_login, got calls=%d tokens=%v", mock.loginCalls, mock.loginTokens)
	}
	mock.mu.Unlock()

	recs := solverState.snapshotRecords()
	if len(recs) == 0 {
		t.Fatalf("expected solver call record")
	}
	first := recs[0]
	if first.PageURL != portalSrv.URL+"/login" || first.SiteKey != "site-key-login" || first.Action != "portal_login" || first.APIKeyHead != "solver-key-xyz" {
		t.Fatalf("unexpected solver call: %+v", first)
	}

	// test_turnstile action should mint a token without logging in or spending points.
	act, err := inst.ExecuteAction(context.Background(), "test_turnstile", nil)
	if err != nil || !act.OK {
		t.Fatalf("test_turnstile action failed: act=%+v err=%v", act, err)
	}
	if act.Data["turnstile_enabled"] != true || act.Data["site_key"] != "site-key-login" || act.Data["token_length"] != len("tok-portal_login") {
		t.Fatalf("unexpected test_turnstile data: %+v", act.Data)
	}
}

func TestDian115TurnstileLoginRetryOnFailed(t *testing.T) {
	mock, portalSrv := newMockPortalServer(t)
	mock.turnstileEnabled = true
	mock.turnstileSiteKey = "site-key-retry"
	mock.expectedLoginTok = "tok-login-2"
	mock.failTurnstileOnce = true

	solverState, solverSrv := newMockSolver(t, "sync")
	solverState.seqTokens["portal_login"] = []string{"tok-login-1", "tok-login-2"}

	p := &Dian115Plugin{}
	p.SetStateDir(t.TempDir())
	raw, err := p.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:       "dian115-turnstile-retry",
		Name:     "TurnstileRetry",
		Type:     "dian115",
		BaseURL:  portalSrv.URL,
		Username: "alice@example.com",
		Password: "pass-alice",
		Extra: map[string]any{
			"turnstile_solver_url": solverSrv.URL,
		},
	})
	if err != nil {
		t.Fatalf("BuildInstance failed: %v", err)
	}
	inst := raw.(*dian115Instance)
	inst.client.minInterval = 0
	t.Cleanup(func() { _ = inst.Close() })

	if err := inst.LoginCheck(context.Background()); err != nil {
		t.Fatalf("LoginCheck retry failed: %v", err)
	}
	mock.mu.Lock()
	tokens := append([]string(nil), mock.loginTokens...)
	loginCalls := mock.loginCalls
	mock.mu.Unlock()
	if loginCalls != 1 || len(tokens) != 2 || tokens[0] != "tok-login-1" || tokens[1] != "tok-login-2" {
		t.Fatalf("expected 2 login attempts (tok-login-1 then tok-login-2), got calls=%d tokens=%v", loginCalls, tokens)
	}
}

func TestDian115TurnstileUnlockWithSolver(t *testing.T) {
	mock, portalSrv := newMockPortalServer(t)
	mock.turnstileEnabled = true
	mock.turnstileSiteKey = "site-key-unlock"
	mock.expectedLoginTok = "tok-portal_login"
	mock.expectedUnlockTok = "tok-portal_unlock"

	_, solverSrv := newMockSolver(t, "sync")

	p := &Dian115Plugin{}
	p.SetStateDir(t.TempDir())
	raw, err := p.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:       "dian115-turnstile-unlock",
		Name:     "TurnstileUnlock",
		Type:     "dian115",
		BaseURL:  portalSrv.URL,
		Username: "alice@example.com",
		Password: "pass-alice",
		Extra: map[string]any{
			"turnstile_solver_url": solverSrv.URL,
		},
	})
	if err != nil {
		t.Fatalf("BuildInstance failed: %v", err)
	}
	inst := raw.(*dian115Instance)
	inst.client.minInterval = 0
	t.Cleanup(func() { _ = inst.Close() })

	res, err := inst.client.UnlockShare(context.Background(), 7001, 1001)
	if err != nil {
		t.Fatalf("UnlockShare with Turnstile solver failed: %v", err)
	}
	if res == nil || !strings.Contains(res.URL, "115cdn.com") {
		t.Fatalf("unexpected unlock result: %+v", res)
	}
	mock.mu.Lock()
	unlockTokens := append([]string(nil), mock.unlockTokens...)
	mock.mu.Unlock()
	if len(unlockTokens) != 1 || unlockTokens[0] != "tok-portal_unlock" {
		t.Fatalf("expected unlock token tok-portal_unlock, got %v", unlockTokens)
	}
}

func TestDian115TurnstileSolverConfigValidation(t *testing.T) {
	p := &Dian115Plugin{}
	p.SetStateDir(t.TempDir())
	_, err := p.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:       "dian115-bad-solver",
		Name:     "BadSolver",
		Type:     "dian115",
		BaseURL:  "https://m.dian115.com",
		Username: "alice@example.com",
		Password: "pass-alice",
		Extra: map[string]any{
			"turnstile_solver_url": "://bad-url",
		},
	})
	if err == nil || !strings.Contains(err.Error(), "Turnstile 求解服务地址无效") {
		t.Fatalf("expected invalid solver url error, got %v", err)
	}
}

func TestDian115ManifestIncludesTurnstileFieldsAndAction(t *testing.T) {
	p := &Dian115Plugin{}
	m := p.Manifest()
	foundURL := false
	for _, f := range m.ConfigSchema.Fields {
		if f.Key == "turnstile_solver_url" {
			foundURL = true
		}
	}
	if !foundURL {
		t.Fatalf("manifest missing turnstile_solver_url config field")
	}
	foundAction := false
	for _, a := range m.Actions {
		if a.ID == "test_turnstile" {
			foundAction = true
		}
	}
	if !foundAction {
		t.Fatalf("manifest missing test_turnstile action")
	}
}
