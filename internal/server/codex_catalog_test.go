package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bacnh85/yardmaster/internal/auth"
	"github.com/bacnh85/yardmaster/internal/config"
	"github.com/bacnh85/yardmaster/internal/provider"
	"github.com/bacnh85/yardmaster/internal/proxy"
	"github.com/bacnh85/yardmaster/internal/store"
)

// codexCatalogServer wires a server whose Codex discovery endpoint is the stub.
func codexCatalogServer(t *testing.T, stub *httptest.Server, providers ...*config.Provider) *Server {
	t.Helper()
	oldURL := codexModelsURL
	codexModelsURL = stub.URL + "/codex/models"
	t.Cleanup(func() { codexModelsURL = oldURL })

	st, err := store.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Config{Providers: providers}
	cfg.Defaults()
	pool := auth.NewOAuthPool(st)
	t.Cleanup(pool.Close)
	pool.RegisterConfig(cfg)
	p := proxy.NewProxy(provider.New(cfg), st, nil)
	p.Pool = pool
	return New(p, auth.NewKeyStore(cfg.Keys), st, "", "", "test")
}

func codexProvider(accounts ...*config.OAuthAcct) *config.Provider {
	return &config.Provider{
		Name: "openai-codex", Prefix: "ocx", Preset: "openai-codex",
		BaseURL: "https://chatgpt.com/backend-api/codex", Wire: "responses",
		Auth:   config.AuthConf{Type: "oauth", OAuth: accounts},
		Models: []string{"gpt-6.1-sol"}, // curated fallback
	}
}

// Live discovery replaces the curated list: a new id the fallback never heard
// of must appear, hidden models must stay out, and subscription rows must not
// claim a per-token price.
func TestCodexCatalogLiveDiscovery(t *testing.T) {
	var gotVersion, gotAuth, gotAcct string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotVersion = r.URL.Query().Get("client_version")
		gotAuth = r.Header.Get("Authorization")
		gotAcct = r.Header.Get("chatgpt-account-id")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"models":[
			{"slug":"gpt-6.2-sol","display_name":"GPT-6.2-Sol","context_window":500000,
			 "input_modalities":["text","image"],"visibility":"list","priority":1,
			 "supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}]},
			{"slug":"gpt-6.2-astra","display_name":"GPT-6.2-Astra","context_window":272000,
			 "visibility":"list","priority":2},
			{"slug":"codex-auto-review","display_name":"Codex Auto Review","visibility":"hide","priority":12}
		]}`)
	}))
	defer stub.Close()
	pv := codexProvider(&config.OAuthAcct{
		Name: "main", Kind: "codex", AccessTok: "at-live",
		AccountID: "acct-42", ExpiresAt: 4102444800,
	})
	s := codexCatalogServer(t, stub, pv)

	metas := s.upstreamModels(context.Background(), pv)
	if len(metas) != 2 {
		t.Fatalf("discovered %d models, want 2 (hide filtered): %+v", len(metas), metas)
	}
	if metas[0].ID != "gpt-6.2-sol" || metas[1].ID != "gpt-6.2-astra" {
		t.Fatalf("ids = %q, %q", metas[0].ID, metas[1].ID)
	}
	sol := metas[0]
	if sol.Context != 500000 || sol.Name != "GPT-6.2-Sol" || !sol.Image || !sol.Reasoning || sol.Family != "responses" {
		t.Fatalf("metadata: %+v", sol)
	}
	// pricing is deliberately unset here: models.dev fills it as reference
	// metadata while dispatch accounting zeroes subscription traffic
	if sol.Input != 0 || sol.Output != 0 {
		t.Fatalf("discovery must not invent prices, got %v/%v", sol.Input, sol.Output)
	}
	// the catalog is account-scoped: same bearer + account id dispatch uses
	if gotVersion == "" {
		t.Fatal("client_version query missing — the Codex endpoint 400s without it")
	}
	if gotAuth != "Bearer at-live" || gotAcct != "acct-42" {
		t.Fatalf("catalog auth = %q / %q", gotAuth, gotAcct)
	}
}

// Discovery failure must degrade to the curated list, never to an empty
// catalog — an expired token or an unreachable host still shows models.
func TestCodexCatalogFallsBackToCurated(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer stub.Close()
	pv := codexProvider(&config.OAuthAcct{
		Name: "main", Kind: "codex", AccessTok: "at-stale", ExpiresAt: 4102444800,
	})
	s := codexCatalogServer(t, stub, pv)

	metas, err := s.catalog(context.Background(), "openai-codex", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(metas) == 0 {
		t.Fatal("empty catalog: a failed discovery must fall back to the curated list")
	}
	seen := map[string]bool{}
	for _, m := range metas {
		seen[m.ID] = true
	}
	if !seen["gpt-6.1-sol"] {
		t.Fatalf("curated fallback id missing: %+v", metas)
	}
}

// A provider with no Codex account (or all accounts disabled) must not call
// the account-scoped endpoint at all.
func TestCodexCatalogSkipsDisabledAccounts(t *testing.T) {
	var hits int
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		fmt.Fprint(w, `{"models":[{"slug":"gpt-6.2-sol","visibility":"list"}]}`)
	}))
	defer stub.Close()
	pv := codexProvider(&config.OAuthAcct{
		Name: "off", Kind: "codex", AccessTok: "at-off", ExpiresAt: 4102444800, Disabled: true,
	})
	s := codexCatalogServer(t, stub, pv)

	if metas := s.upstreamModels(context.Background(), pv); len(metas) != 0 {
		t.Fatalf("disabled-only provider discovered %+v", metas)
	}
	if hits != 0 {
		t.Fatalf("disabled account hit the catalog endpoint %d time(s)", hits)
	}
}