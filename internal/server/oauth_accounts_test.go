package server

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacnh85/yardmaster/internal/auth"
	"github.com/bacnh85/yardmaster/internal/config"
	"github.com/bacnh85/yardmaster/internal/provider"
	"github.com/bacnh85/yardmaster/internal/proxy"
	"github.com/bacnh85/yardmaster/internal/store"
)

// codexAccountServer wires an admin server whose config already holds a
// two-account Codex provider (so enable/disable/remove has something to act on).
func codexAccountServer(t *testing.T) (*Server, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := &config.Config{Providers: []*config.Provider{{
		Name: "openai-codex", Prefix: "ocx", Wire: "responses",
		BaseURL: "https://chatgpt.com/backend-api/codex", Preset: "openai-codex",
		Auth: config.AuthConf{Type: "oauth", OAuth: []*config.OAuthAcct{
			{Name: "a1", Kind: "codex", RefreshTok: "rt-1", AccountID: "acct-1"},
			{Name: "a2", Kind: "codex", RefreshTok: "rt-2", AccountID: "acct-2"},
		}},
		Models: []string{"gpt-5.6-luna"},
	}}}
	cfg.Defaults()
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	// seed a persisted token row so removal can prove it is deleted
	st.SaveOAuth("openai-codex", "a1", "at", "rt-1", 1)
	p := proxy.NewProxy(provider.New(cfg), st, nil)
	pool := auth.NewOAuthPool(st)
	t.Cleanup(pool.Close)
	pool.RegisterConfig(cfg)
	p.Pool = pool
	s := New(p, auth.NewKeyStore(nil), st, path, "pw", "test")
	return s, path
}

func TestAccountDisableAndRemove(t *testing.T) {
	s, path := codexAccountServer(t)

	// disable a1
	rec := httptest.NewRecorder()
	s.handleAccountMutate(rec, httptest.NewRequest("PUT", "/x",
		strings.NewReader(`{"disabled":true}`)), "openai-codex/accounts/a1", false)
	if rec.Code != 200 {
		t.Fatalf("disable: HTTP %d %s", rec.Code, rec.Body.String())
	}
	cfg, _ := config.Load(path)
	if !cfg.Providers[0].Auth.OAuth[0].Disabled {
		t.Fatal("a1 not disabled")
	}
	if cfg.Providers[0].Auth.OAuth[1].Disabled {
		t.Fatal("a2 must be untouched")
	}

	// re-enable
	rec = httptest.NewRecorder()
	s.handleAccountMutate(rec, httptest.NewRequest("PUT", "/x",
		strings.NewReader(`{"disabled":false}`)), "openai-codex/accounts/a1", false)
	cfg, _ = config.Load(path)
	if cfg.Providers[0].Auth.OAuth[0].Disabled {
		t.Fatal("a1 not re-enabled")
	}

	// remove a1: config row, DB token row and the live pool entry all go
	rec = httptest.NewRecorder()
	s.handleAccountMutate(rec, httptest.NewRequest("DELETE", "/x", nil), "openai-codex/accounts/a1", true)
	if rec.Code != 200 {
		t.Fatalf("remove: HTTP %d %s", rec.Code, rec.Body.String())
	}
	cfg, _ = config.Load(path)
	if len(cfg.Providers[0].Auth.OAuth) != 1 || cfg.Providers[0].Auth.OAuth[0].Name != "a2" {
		t.Fatalf("config accounts: %+v", cfg.Providers[0].Auth.OAuth)
	}
	if _, rt, _ := s.Store.LoadOAuth("openai-codex", "a1"); rt != "" {
		t.Fatalf("token row survived removal: %q", rt)
	}
	// pool pruning: a removed account must not stay dispatchable
	if st := s.Proxy.Pool.States("openai-codex"); len(st) != 1 || st["a2"].Name != "a2" {
		t.Fatalf("pool still holds the removed account: %+v", st)
	}
}

func TestAccountMutateUnknownTargets(t *testing.T) {
	s, _ := codexAccountServer(t)
	rec := httptest.NewRecorder()
	s.handleAccountMutate(rec, httptest.NewRequest("PUT", "/x", strings.NewReader(`{}`)), "nope/accounts/a1", false)
	if rec.Code != 400 {
		t.Fatalf("unknown provider: HTTP %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.handleAccountMutate(rec, httptest.NewRequest("PUT", "/x", strings.NewReader(`{}`)), "openai-codex/accounts/ghost", false)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "no account") {
		t.Fatalf("unknown account: HTTP %d %s", rec.Code, rec.Body.String())
	}
}

// Provider GET must never leak token material — only status metadata.
func TestProviderListHidesOAuthSecrets(t *testing.T) {
	s, _ := codexAccountServer(t)
	rec := httptest.NewRecorder()
	s.handleAdmin(rec, httptest.NewRequest("GET", "/admin/api/providers", nil))
	body := rec.Body.String()
	for _, leak := range []string{"rt-1", "rt-2", "acct-1", "refresh_token", "access_token"} {
		if strings.Contains(body, leak) {
			t.Fatalf("providers GET leaks %q: %s", leak, body)
		}
	}
	var out struct {
		Providers []struct {
			Name     string           `json:"name"`
			Accounts []map[string]any `json:"accounts"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Providers) != 1 || len(out.Providers[0].Accounts) != 2 {
		t.Fatalf("providers payload: %s", body)
	}
}
