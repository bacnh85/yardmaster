// Package server wires HTTP handlers: OpenAI + Anthropic endpoints, admin API,
// and the embedded dashboard.
package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bacnh85/yardmaster/internal/auth"
	"github.com/bacnh85/yardmaster/internal/config"
	"github.com/bacnh85/yardmaster/internal/provider"
	"github.com/bacnh85/yardmaster/internal/proxy"
	"github.com/bacnh85/yardmaster/internal/store"
	"github.com/bacnh85/yardmaster/internal/translate"
	"github.com/bacnh85/yardmaster/web"
)

type Server struct {
	Proxy      *proxy.Proxy
	Keys       *auth.KeyStore
	Store      *store.Store
	ConfigPath string
	Version    string

	adminMu       sync.Mutex
	adminPass     string
	syncAdminPass bool
	sessions      map[string]store.AdminSession
	sso           *ssoManager
	configMu      sync.Mutex
	// login throttle: per client IP consecutive failure count + ban deadline.
	// Keyed by the raw host part of RemoteAddr — no trusted-proxy header
	// parsing (X-Forwarded-For is client-controlled unless a trusted proxy
	// rewrites it; per instructions we do not attempt it).
	loginFails  map[string]int
	loginBanTil map[string]time.Time

	budgets      budgetCache
	shutdownCh   chan struct{}
	shutdownOnce sync.Once
}

// budgetCache is the per-key month-to-date spend cache behind the budget
// gate: 60s TTL, lazily populated. The budget gate runs on every request
// ahead of dispatch, but the spend number comes from an indexed SUM over
// request history — caching keeps the gate O(1) in practice. Freshness is
// deliberately loose: cost rows land via the store's async batch writer, so
// enforcement already lags the flush window; +60s of cache skew is within
// the same error budget as MonthSpend's own lag.
type budgetCache struct {
	mu    sync.Mutex
	spend map[string]spendCacheEntry
}

// budgetCacheTTL is how long a cached spend answer stays authoritative.
const budgetCacheTTL = 60 * time.Second

type spendCacheEntry struct {
	spend     float64
	checkedAt time.Time
}

// monthSpendCached returns a key's month-to-date spend, hitting the store
// only on a TTL miss. A store error bypasses the cache and reads as
// unlimited — a DB hiccup must not 429 every key on the box.
func (s *Server) monthSpendCached(name string, sinceUnixMS int64) (float64, error) {
	s.budgets.mu.Lock()
	if e, ok := s.budgets.spend[name]; ok && time.Since(e.checkedAt) < budgetCacheTTL {
		s.budgets.mu.Unlock()
		return e.spend, nil
	}
	s.budgets.mu.Unlock()

	spend, err := s.Store.MonthSpend(name, sinceUnixMS)
	if err != nil {
		return 0, err
	}

	s.budgets.mu.Lock()
	if s.budgets.spend == nil {
		s.budgets.spend = map[string]spendCacheEntry{}
	}
	s.budgets.spend[name] = spendCacheEntry{spend: spend, checkedAt: time.Now()}
	s.budgets.mu.Unlock()
	return spend, nil
}

func New(p *proxy.Proxy, keys *auth.KeyStore, st *store.Store, cfgPath, adminPass, version string) *Server {
	// quota-aware routing: skip providers whose billing source reports
	// exhausted (skip_when_exhausted). Guarded like the quota cache: the
	// hook is only attached when some provider maps to a quota source —
	// no source, no exhaustion, plain routing. p may be nil in tests that
	// exercise admin handlers without a proxy.
	var ssoCfg *config.SSOConfig
	syncAdminPass := true
	if p != nil {
		if p.Reg != nil {
			if cfg := p.Reg.Config(); cfg != nil {
				ssoCfg = cfg.SSO
				syncAdminPass = cfg.AdminPassword == adminPass
			}
			// prefixed wildcard providers (openrouter "or/...") advertise and
			// resolve from the warm upstream catalog — cache-hit only, the models
			// path must never fetch upstream (see Registry.WildcardCatalog).
			p.Reg.WildcardCatalog = wildcardCatalogIDs
			if hasQuotaSource(p.Reg.Config().Providers) {
				p.SetQuotaExhausted(quotaExhausted)
			}
		}
	}
	return &Server{
		Proxy: p, Keys: keys, Store: st,
		ConfigPath: cfgPath, Version: version,
		adminPass: adminPass, syncAdminPass: syncAdminPass,
		sessions:   map[string]store.AdminSession{},
		sso:        newSSOManager(ssoCfg),
		loginFails: map[string]int{}, loginBanTil: map[string]time.Time{},
		shutdownCh: make(chan struct{}),
	}
}

// BeginShutdown signals long-lived admin streams (like /admin/api/live SSE) to
// terminate immediately rather than blocking http.Server.Shutdown.
func (s *Server) BeginShutdown() {
	if s == nil || s.shutdownCh == nil {
		return
	}
	s.shutdownOnce.Do(func() { close(s.shutdownCh) })
}

// ConfigureSSO applies an updated SSO configuration without restarting.
func (s *Server) ConfigureSSO(cfg *config.SSOConfig) {
	if s.sso == nil {
		s.sso = newSSOManager(cfg)
		return
	}
	s.sso.Configure(cfg)
}

// countTokensPath is exempt from the budget gate: an agent over budget must
// stay able to count tokens — the tool it uses to trim context (and spend)
// back under the cap. Auth + RPM still apply.
const countTokensPath = "/v1/messages/count_tokens"

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.wrap(s.Proxy.ServeChat))
	mux.HandleFunc("POST /v1/responses", s.wrap(s.Proxy.ServeResponses))
	mux.HandleFunc("POST /v1/messages", s.wrap(s.Proxy.ServeMessages))
	// Gemini-native wire: the model rides the path (ServeMux patterns are
	// exact-match, so both streaming variants are registered; alt=sse decides
	// streaming inside the handler).
	mux.HandleFunc("POST /v1beta/models/", s.wrap(s.Proxy.ServeGemini))
	mux.HandleFunc("GET /v1beta/models", s.wrap(s.handleGeminiModels))
	mux.HandleFunc("POST "+countTokensPath, s.wrap(s.wrapCountTokens))
	// System One decision wire: /v1/systemone canonical (TypeSafe-SDK and
	// OpenRouter-SystemOne compatible via TYPESAFE_BASE_URL=https://<host>/v1);
	// /v1/decisions + /v1/classifier are aliases of the same handler.
	mux.HandleFunc("POST /v1/systemone", s.wrap(s.Proxy.ServeClassifier))
	mux.HandleFunc("POST /v1/decisions", s.wrap(s.Proxy.ServeClassifier))
	mux.HandleFunc("POST /v1/classifier", s.wrap(s.Proxy.ServeClassifier))
	mux.HandleFunc("GET /v1/models", s.wrap(s.handleModels))
	mux.HandleFunc("GET /v1/systemone/models", s.wrap(s.handleSystemoneModels))
	mux.HandleFunc("GET /v1/usage", s.wrap(s.handleUsage))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /admin/auth/status", s.handleAuthStatus)
	mux.HandleFunc("GET /admin/auth/login", s.handleSSOLogin)
	mux.HandleFunc("GET /admin/auth/callback", s.handleSSOCallback)
	mux.HandleFunc("POST /admin/api/login", s.handleLogin)
	mux.HandleFunc("POST /admin/api/logout", s.handleLogout)
	mux.HandleFunc("/admin/api/", s.wrapAdmin(s.handleAdmin))
	mux.HandleFunc("/", s.handleStatic)
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		if !strings.HasPrefix(r.URL.Path, "/v1/") && !strings.HasPrefix(r.URL.Path, "/v1beta/") {
			h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		}
		next.ServeHTTP(w, r)
	})
}

// wrap applies inbound auth + request timing.
func (s *Server) wrap(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		k, err := s.authenticate(r)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			if errors.Is(err, auth.ErrRateLimited) {
				// RPM exhaustion is transient: 429 + Retry-After so agents back
				// off and retry instead of treating it as a fatal bad-key 401.
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(429)
				json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
					"message": fmt.Sprintf("key rate limit exceeded (%d requests per minute)", k.RPM), "type": "rate_limit_error"}})
				return
			}
			w.WriteHeader(401)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"message": "invalid or missing API key", "type": "authentication_error"}})
			return
		}
		if k.MonthlyUSD > 0 && r.URL.Path != countTokensPath {
			if spent, limit, ok := s.budgetExceeded(k); ok {
				// Budget exhaustion is month-scoped, not transient in the RPM
				// sense, but Retry-After still names the reset: seconds until
				// the 1st of next month (local tz), when spend starts from 0.
				w.Header().Set("Retry-After", strconv.Itoa(int(time.Until(nextMonthStart()).Seconds())))
				w.WriteHeader(429)
				json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
					"message": fmt.Sprintf("key %q monthly budget exceeded: $%.2f spent of $%.2f cap for this month", k.Name, spent, limit),
					"type":    "budget_exceeded"}})
				return
			}
		}
		ctx := r.Context()
		ctx = proxy.WithStartTime(ctx, start)
		ctx = proxy.WithInboundKey(ctx, k.Name)
		ctx = proxy.WithInboundAllow(ctx, k.Allow)
		ctx = context.WithValue(ctx, inboundKeyCtx{}, k) // full key config for e.g. GET /v1/usage
		h(w, r.WithContext(ctx))
	}
}

type inboundKeyCtx struct{}

// inboundKey returns the authenticated *config.Key from wrap's context.
func inboundKey(r *http.Request) *config.Key {
	k, _ := r.Context().Value(inboundKeyCtx{}).(*config.Key)
	return k
}

// nextMonthStart is the local-time first of next month, midnight — when
// month-to-date spend resets and a budget gate reopens.
func nextMonthStart() time.Time {
	now := time.Now()
	return time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, now.Location())
}

// monthStartUnixMS is this calendar month's local midnight in unix ms — the
// MonthSpend window.
func monthStartUnixMS() int64 {
	now := time.Now()
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).UnixMilli()
}

// budgetExceeded reports whether key is over its monthly_usd cap. Keys
// without a budget (0) never reach here. A store error or nil store reads as
// unlimited — enforcement is best-effort, never a self-inflicted outage.
func (s *Server) budgetExceeded(k *config.Key) (spent, limit float64, exceeded bool) {
	spent, err := s.monthSpendCached(k.Name, monthStartUnixMS())
	if err != nil {
		return 0, k.MonthlyUSD, false
	}
	return spent, k.MonthlyUSD, spent >= k.MonthlyUSD
}

// budgetInvalidate drops a key's cached spend — on delete/rename, so a later
// key reusing the name never inherits a dead key's spend window.
func (s *Server) budgetInvalidate(name string) {
	s.budgets.mu.Lock()
	delete(s.budgets.spend, name)
	s.budgets.mu.Unlock()
}

// monthSpentFresh forces a fresh MonthSpend for the admin keys page so the
// dashboard's spend/limit view matches what the gate decides next; the fresh
// read also refreshes the gate's cache entry. 0 on store error (display-only
// column — one bad SUM must not blank the keys page).
func (s *Server) monthSpentFresh(name string) float64 {
	s.budgetInvalidate(name)
	spent, err := s.monthSpendCached(name, monthStartUnixMS())
	if err != nil {
		return 0
	}
	return spent
}

// monthLimitPct is month-to-date spend as a share of the cap, 0-100+ (100 is
// exactly at budget; >100 is over). 0 when unlimited — there is no cap to
// divide by.
func (s *Server) monthLimitPct(k *config.Key) float64 {
	if k.MonthlyUSD <= 0 {
		return 0
	}
	return s.monthSpentFresh(k.Name) / k.MonthlyUSD * 100
}

func (s *Server) authenticate(r *http.Request) (*config.Key, error) {
	key := ""
	if ah := r.Header.Get("Authorization"); strings.HasPrefix(ah, "Bearer ") {
		key = strings.TrimPrefix(ah, "Bearer ")
	}
	if key == "" {
		key = r.Header.Get("x-api-key")
	}
	if key == "" {
		// Gemini-native clients (x-goog-api-key; read last so the
		// openai/anthropic conventions keep winning)
		key = r.Header.Get("x-goog-api-key")
	}
	if key == "" {
		return nil, auth.ErrUnknownKey
	}
	return s.Keys.Check(key)
}

func (s *Server) wrapCountTokens(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	var req map[string]any
	if json.Unmarshal(body, &req) != nil {
		http.Error(w, "bad json", 400)
		return
	}
	// Real count first (same-wire anthropic upstream); the chars/4 estimate
	// undercounts badly and Claude Code trims context off this number, so the
	// exact path matters — estimate is only the fallback shape.
	n, ok := s.Proxy.CountTokens(r.Context(), body)
	if !ok {
		n = translate.CountTokensEstimate(req)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"input_tokens": n})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	// Field names follow what the pi-router extension's mapModel() reads:
	// context_length / max_output_tokens / capabilities.vision.
	type caps struct {
		Vision bool `json:"vision,omitempty"`
	}
	type model struct {
		ID            string `json:"id"`
		Object        string `json:"object"`
		Owned         string `json:"owned_by"`
		ContextLength int    `json:"context_length,omitempty"`
		MaxOutTokens  int    `json:"max_output_tokens,omitempty"`
		Capabilities  *caps  `json:"capabilities,omitempty"`
	}
	data := make([]model, 0) // never nil — empty registry must marshal as [], not null
	seen := map[string]bool{}
	allow := inboundKey(r).Allow
	metas := cachedCatalogMetas(s.Proxy.Reg.Config().Providers)
	for _, m := range s.Proxy.Reg.Models() {
		if !provider.KeyAllowed(allow, m) {
			continue // same matcher Registry.Resolve enforces — scoped keys see only routable ids
		}
		if seen[m] {
			continue
		}
		seen[m] = true
		entry := model{ID: m, Object: "model", Owned: "yardmaster"}
		if mm, ok := lookupMeta(metas, m); ok && (mm.Context > 0 || mm.Image) {
			entry.ContextLength = mm.Context
			entry.MaxOutTokens = mm.MaxOutput
			entry.Capabilities = &caps{Vision: mm.Image}
		}
		data = append(data, entry)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

// handleSystemoneModels lists decision-model ids (classifier-wire providers)
// as /v1/systemone resolves them. /v1/models deliberately excludes them —
// chat advertisement must stay clean; this is the discovery path for System
// One clients (pi-classifier model picker).
// decisionModelIDs lists decision-model ids (classifier combos + classifier-wire
// providers, prefixed ids) with their owner ("combo" or provider name) — the
// shared source for /v1/systemone/models and the admin "routable" picker
// endpoint. Disjoint from Registry.Models() (which already excludes decision
// combos and classifier providers).
func (s *Server) decisionModelIDs() []struct{ ID, Owned string } {
	seen := map[string]bool{}
	var out []struct{ ID, Owned string }
	for _, cb := range s.Proxy.Reg.Config().Combos {
		if !s.Proxy.Reg.ClassifierCombo(cb) {
			continue // chat combos live on /v1/models
		}
		id := config.ComboID(cb.Name)
		if !seen[id] {
			seen[id] = true
			out = append(out, struct{ ID, Owned string }{id, "combo"})
		}
	}
	for _, p := range s.Proxy.Reg.Config().Providers {
		if p.Disabled || p.Wire != proxy.WireClassifier {
			continue
		}
		for _, m := range p.Models {
			// inlined prefix rule — advertised() is unexported in internal/provider
			id := m
			if p.Prefix != "" {
				id = p.Prefix + "/" + m
			}
			if !seen[id] {
				seen[id] = true
				out = append(out, struct{ ID, Owned string }{id, p.Name})
			}
		}
	}
	return out
}

func (s *Server) handleSystemoneModels(w http.ResponseWriter, r *http.Request) {
	type model struct {
		ID     string `json:"id"`
		Object string `json:"object"`
		Owned  string `json:"owned_by"`
		Family string `json:"family"`
	}
	data := make([]model, 0) // never nil — empty registry must marshal as [], not null
	allow := inboundKey(r).Allow
	for _, d := range s.decisionModelIDs() {
		if !provider.KeyAllowed(allow, d.ID) {
			continue
		}
		data = append(data, model{ID: d.ID, Object: "model", Owned: d.Owned, Family: "classifier"})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

// handleGeminiModels serves GET /v1beta/models — the Gemini CLI's discovery
// shape (name + supportedGenerationMethods). Same ids as /v1/models; the
// gemini wire carries no pricing/context metadata.
func (s *Server) handleGeminiModels(w http.ResponseWriter, r *http.Request) {
	seen := map[string]bool{}
	type gm struct {
		Name                       string   `json:"name"`
		SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
	}
	models := make([]gm, 0) // never nil — empty registry marshals as []
	allow := inboundKey(r).Allow
	for _, m := range s.Proxy.Reg.Models() {
		if !provider.KeyAllowed(allow, m) {
			continue
		}
		if seen[m] {
			continue
		}
		seen[m] = true
		models = append(models, gm{Name: m,
			SupportedGenerationMethods: []string{"generateContent", "streamGenerateContent"}})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"models": models})
}

// lookupMeta finds catalog metadata for an advertised id, trying the id
// verbatim then with a known provider prefix stripped.
func lookupMeta(metas map[string]ModelMeta, id string) (ModelMeta, bool) {
	if mm, ok := metas[canonModelID(id)]; ok {
		return mm, true
	}
	if i := strings.IndexByte(id, '/'); i > 0 {
		if mm, ok := metas[canonModelID(id[i+1:])]; ok {
			return mm, true
		}
	}
	return ModelMeta{}, false
}

// cachedCatalogMetas merges the providers' in-cache catalogs into one
// canon-id → meta map, plus each provider's curated ids the catalog omits
// (manually added models) enriched from the ALREADY-LOADED models.dev snapshot.
// Cache-hit only on both counts — this runs on the agent-facing /v1/models
// path, so it must never fetch upstream OR models.dev (modelsDevCached, not
// modelsDevSnapshot: the latter would retry a 15s fetch per request when
// models.dev is down, serialized behind modelsDevMu).
//
// Prefixed providers also get "prefix/id" keys: the same id on two providers
// carries DIFFERENT context/window/capabilities (openai gpt-5.4 is 1050000,
// cmdcode's copy is 400000; ChatGPT gpt-6.2-sol is 500000, others 1050000), so
// an advertised "prefix/id" must resolve to ITS provider's row — the bare-id
// first-wins entry would report a sibling's numbers.
func cachedCatalogMetas(providers []*config.Provider) map[string]ModelMeta {
	out := map[string]ModelMeta{}
	dev, devFlat := modelsDevCached()
	for _, p := range providers {
		e, ok := catalogCache.Load(p.BaseURL)
		var cached []ModelMeta
		if ok {
			cached = e.(catalogEntry).models
		}
		metas := append(append([]ModelMeta{}, cached...), curatedMetas(p, cached, dev, devFlat)...)
		for _, mm := range metas {
			k := canonModelID(mm.ID)
			if _, dup := out[k]; !dup {
				out[k] = mm // bare id: first provider wins (unprefixed advertisement)
			}
			if p.Prefix != "" {
				pk := canonModelID(p.Prefix + "/" + mm.ID)
				if _, dup := out[pk]; !dup {
					out[pk] = mm // prefixed id: this provider's own row
				}
			}
		}
	}
	return out
}

// ---- admin ----

// loginBanWindow is how long an IP stays banned after 5 consecutive failures;
// loginMaxFails is the consecutive-failure threshold. Success resets the count.
const (
	loginMaxFails   = 5
	loginBanWindow  = 30 * time.Minute
	loginRetryAfter = 1800 // seconds, mirrors loginBanWindow
)

func sessionTokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func (s *Server) getAdminPass() string {
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	return s.adminPass
}

func (s *Server) hasAdminPass() bool {
	return s.getAdminPass() != ""
}

func (s *Server) revokeSessionsByType(authType string) {
	s.adminMu.Lock()
	for h, sess := range s.sessions {
		if sess.AuthType == authType {
			delete(s.sessions, h)
		}
	}
	s.adminMu.Unlock()
	if s.Store != nil {
		_ = s.Store.DeleteAdminSessionsByType(authType)
	}
}

func (s *Server) pruneMemorySessions(now time.Time) {
	s.adminMu.Lock()
	for h, sess := range s.sessions {
		if !now.Before(sess.ExpiresAt) {
			delete(s.sessions, h)
		}
	}
	s.adminMu.Unlock()
}

func (s *Server) isAllowedOriginHost(r *http.Request, host string) bool {
	if host == "" {
		return false
	}
	var cfg *config.SSOConfig
	if s.sso != nil {
		cfg = s.sso.config()
	}
	if r.Host != "" && strings.EqualFold(host, r.Host) {
		return true
	}
	if cfg != nil && cfg.TrustProxy {
		if xfh := firstHeaderToken(r.Header.Get("X-Forwarded-Host")); xfh != "" && strings.EqualFold(host, xfh) {
			return true
		}
	}
	if cfg != nil && cfg.RedirectURL != "" {
		if ru, err := url.Parse(cfg.RedirectURL); err == nil && ru.Host != "" && strings.EqualFold(host, ru.Host) {
			return true
		}
	}
	return false
}

func (s *Server) checkSameOrigin(r *http.Request) bool {
	sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	if sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		return err == nil && s.isAllowedOriginHost(r, u.Host)
	}
	if referer := strings.TrimSpace(r.Header.Get("Referer")); referer != "" {
		u, err := url.Parse(referer)
		return err == nil && s.isAllowedOriginHost(r, u.Host)
	}
	return r.Header.Get("X-Yardmaster-CSRF") == "1" || sfs == "same-origin" || sfs == "none"
}

func (s *Server) issueSession(w http.ResponseWriter, r *http.Request, sess store.AdminSession) error {
	tok := make([]byte, 24)
	if _, err := rand.Read(tok); err != nil {
		return err
	}
	token := hex.EncodeToString(tok)
	hash := sessionTokenHash(token)
	sess.TokenHash = hash
	now := time.Now()
	if sess.ExpiresAt.IsZero() {
		sess.ExpiresAt = now.Add(7 * 24 * time.Hour)
	}
	var prevHash string
	if prev, err := r.Cookie("ar_admin"); err == nil && prev.Value != "" {
		prevHash = sessionTokenHash(prev.Value)
	}

	s.adminMu.Lock()
	if prevHash != "" {
		delete(s.sessions, prevHash)
	}
	if len(s.sessions) > 256 {
		for h, existing := range s.sessions {
			if !now.Before(existing.ExpiresAt) {
				delete(s.sessions, h)
			}
		}
	}
	s.sessions[hash] = sess
	s.adminMu.Unlock()

	if s.Store != nil {
		if prevHash != "" {
			_ = s.Store.DeleteAdminSession(prevHash)
		}
		if err := s.Store.SaveAdminSession(sess); err != nil {
			fmt.Printf("session persist failed: %v\n", err)
		}
	}
	var ssoCfg *config.SSOConfig
	if s.sso != nil {
		ssoCfg = s.sso.config()
	}
	http.SetCookie(w, &http.Cookie{
		Name: "ar_admin", Value: token, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: 7 * 24 * 3600,
		Secure: isRequestHTTPS(r, ssoCfg),
	})
	return nil
}

func clientIP(r *http.Request) string {
	// host part of RemoteAddr only — no trusted-proxy header parsing
	// (X-Forwarded-For is client-controlled unless a trusted proxy rewrites it).
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip == "" {
		ip = r.RemoteAddr
	}
	return ip
}

func (s *Server) isLoginBanned(ip string) bool {
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	until, banned := s.loginBanTil[ip]
	return banned && time.Now().Before(until)
}

func (s *Server) recordLoginFail(ip string) {
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	if s.loginFails == nil {
		s.loginFails = map[string]int{}
	}
	if s.loginBanTil == nil {
		s.loginBanTil = map[string]time.Time{}
	}
	s.loginFails[ip]++
	if s.loginFails[ip] >= loginMaxFails {
		s.loginBanTil[ip] = time.Now().Add(loginBanWindow)
	}
	// the failure maps never expire on their own — a scanner rotating
	// source IPs would grow them forever. Purge in place once large:
	// lapsed bans and stale counts go; live entries stay and counts
	// re-populate on the next failure.
	if len(s.loginFails) > 1000 {
		cutoff := time.Now().Add(-loginBanWindow)
		for f := range s.loginFails {
			if f == ip {
				continue // never purge the requester's own fresh count
			}
			if _, banned := s.loginBanTil[f]; !banned || s.loginBanTil[f].Before(cutoff) {
				delete(s.loginFails, f)
			}
		}
		for f, until := range s.loginBanTil {
			if until.Before(cutoff) {
				delete(s.loginBanTil, f)
			}
		}
	}
}

func (s *Server) clearLoginFails(ip string) {
	s.adminMu.Lock()
	delete(s.loginFails, ip) // success resets the consecutive-failure counter
	s.adminMu.Unlock()
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if s.passwordLoginDisabled() {
		http.Error(w, "password login is disabled", 403)
		return
	}
	ip := clientIP(r)
	if s.isLoginBanned(ip) {
		// banned IPs get 429 even with the correct password — the ban is the point
		w.Header().Set("Retry-After", strconv.Itoa(loginRetryAfter))
		http.Error(w, "too many failed login attempts", 429)
		return
	}
	adminPass := s.getAdminPass()

	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "bad json", 400)
		return
	}
	if !config.VerifyPassword(req.Password, adminPass) {
		s.recordLoginFail(ip)
		http.Error(w, "unauthorized", 401)
		return
	}
	s.clearLoginFails(ip)
	if err := s.issueSession(w, r, store.AdminSession{AuthType: "password", Name: "admin"}); err != nil {
		http.Error(w, "entropy failure", 500)
		return
	}
	w.Write([]byte(`{"ok":true}`))
}

func (s *Server) sessionAllowed(sess store.AdminSession) bool {
	switch sess.AuthType {
	case "oidc":
		return s.sso != nil && s.sso.enabled()
	case "password":
		return !s.passwordLoginDisabled() && s.hasAdminPass()
	default:
		return true
	}
}

func (s *Server) authenticateAdmin(r *http.Request) (store.AdminSession, bool, bool) {
	// AR_ALLOW_ANON_ADMIN=1: demo/screenshot mode — dashboard open without login.
	// Never enable on a routed interface.
	if os.Getenv("AR_ALLOW_ANON_ADMIN") == "1" {
		return store.AdminSession{AuthType: "anon", Name: "anon"}, true, false
	}
	if c, err := r.Cookie("ar_admin"); err == nil && c.Value != "" {
		hash := sessionTokenHash(c.Value)
		s.adminMu.Lock()
		sess, ok := s.sessions[hash]
		if ok && !time.Now().Before(sess.ExpiresAt) {
			delete(s.sessions, hash)
			ok = false
		}
		s.adminMu.Unlock()
		if ok {
			if !s.sessionAllowed(sess) {
				return store.AdminSession{}, false, false
			}
			return sess, true, false
		}
		if s.Store != nil {
			if loaded, found, err := s.Store.LoadAdminSession(hash); err == nil && found {
				if !s.sessionAllowed(loaded) {
					return store.AdminSession{}, false, false
				}
				s.adminMu.Lock()
				s.sessions[hash] = loaded
				s.adminMu.Unlock()
				return loaded, true, false
			}
		}
	}
	if !s.passwordLoginDisabled() {
		if _, pw, hasBasic := r.BasicAuth(); hasBasic {
			ip := clientIP(r)
			if s.isLoginBanned(ip) {
				return store.AdminSession{}, false, true
			}
			adminPass := s.getAdminPass()
			if config.VerifyPassword(pw, adminPass) {
				s.clearLoginFails(ip)
				return store.AdminSession{AuthType: "basic", Name: "admin"}, true, false
			}
			s.recordLoginFail(ip)
		}
	}
	return store.AdminSession{}, false, false
}

func (s *Server) currentSession(r *http.Request) (store.AdminSession, bool) {
	sess, ok, _ := s.authenticateAdmin(r)
	return sess, ok
}

func (s *Server) adminAuthed(r *http.Request) bool {
	_, ok := s.currentSession(r)
	return ok
}

func (s *Server) wrapAdmin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok, banned := s.authenticateAdmin(r)
		if banned {
			w.Header().Set("Retry-After", strconv.Itoa(loginRetryAfter))
			http.Error(w, "too many failed login attempts", 429)
			return
		}
		if !ok {
			http.Error(w, "unauthorized", 401)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions &&
			(sess.AuthType == "password" || sess.AuthType == "oidc") && !s.checkSameOrigin(r) {
			http.Error(w, "forbidden (origin mismatch)", 403)
			return
		}
		h(w, r)
	}
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/admin/api/")
	q := r.URL.Query()
	writeJSON := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	switch {
	case path == "version" && r.Method == "GET":
		writeJSON(map[string]any{"version": s.Version})
	case path == "summary" && r.Method == "GET":
		hours, _ := strconv.Atoi(q.Get("hours"))
		if hours <= 0 {
			hours = 24
		}
		sum, err := s.Store.SummarySince(time.Duration(hours)*time.Hour, q.Get("bucket"))
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		inflight, total := s.Proxy.Stats()
		sum.Bucket = q.Get("bucket")
		s.cacheSaved(sum, time.Duration(hours)*time.Hour)
		writeJSON(map[string]any{"summary": sum, "inflight": inflight, "total": total})
	case path == "requests" && r.Method == "GET":
		limit, _ := strconv.Atoi(q.Get("limit"))
		before, _ := strconv.ParseInt(q.Get("before"), 10, 64) // keyset page cursor (id)
		rows, err := s.Store.Recent(limit, before)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(map[string]any{"requests": rows})
	case path == "breakdown" && r.Method == "GET":
		by := q.Get("by")
		if by != "model" && by != "provider" && by != "key_name" {
			http.Error(w, "by must be model|provider|key_name", 400)
			return
		}
		hours, _ := strconv.Atoi(q.Get("hours"))
		if hours <= 0 {
			hours = 24
		}
		rows, err := s.Store.BreakdownBy(by, time.Duration(hours)*time.Hour)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(map[string]any{"breakdown": rows})
	case path == "timeseries" && r.Method == "GET":
		by := q.Get("by")
		if by != "model" {
			http.Error(w, "by must be model", 400)
		} else if hours, _ := strconv.Atoi(q.Get("hours")); hours <= 0 {
			http.Error(w, "hours must be > 0", 400)
		} else if rows, err := s.Store.TimeSeriesByModel(time.Duration(hours)*time.Hour, q.Get("bucket")); err != nil {
			http.Error(w, err.Error(), 500)
		} else {
			// ponytail: payload is buckets×models — small, no pagination
			writeJSON(map[string]any{"series": rows})
		}
	case path == "keys" && r.Method == "GET":
		lastUsed, err := s.Store.KeyLastUsed() // nil store → empty map
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		out := make([]map[string]any, 0, len(s.Proxy.Reg.Config().Keys))
		for _, k := range s.Proxy.Reg.Config().Keys {
			spent := s.monthSpentFresh(k.Name)
			row := map[string]any{
				"name": k.Name, "key_suffix": suffix(k.Key), "allow": k.Allow, "rpm": k.RPM,
				"usage": k.Usage, // nil = allowed (default ON)
				"id":    keyID(k.Key),
				// unix ms, same unit as last_used so the UI renders both with one formatter
				"created_at": k.CreatedAt,
				"last_used":  lastUsed[k.Name],
				// month-to-date spend vs the monthly_usd cap (0 = unlimited)
				"monthly_usd": k.MonthlyUSD,
				"month_spent": spent,
			}
			if k.MonthlyUSD > 0 {
				row["month_limit_pct"] = spent / k.MonthlyUSD * 100 // omitted when unlimited
			}
			out = append(out, row)
		}
		writeJSON(map[string]any{"keys": out})
	case path == "providers" && r.Method == "GET":
		out := make([]map[string]any, 0, len(s.Proxy.Reg.Config().Providers))
		for _, p := range s.Proxy.Reg.Config().Providers {
			conns := make([]map[string]any, 0, len(p.Auth.Keys))
			for i, k := range p.Auth.Keys {
				conns = append(conns, map[string]any{"label": p.Auth.KeyLabel(i), "suffix": suffix(k),
					"disabled": i < len(p.Auth.KeyDisabled) && p.Auth.KeyDisabled[i]})
			}
			out = append(out, map[string]any{
				"name": p.Name, "wire": p.Wire, "base_url": p.BaseURL, "proxy_url": p.ProxyURL,
				"models": nonNil(p.Models), "dispatch_interval_ms": p.DispatchIntervalMS,
				"dispatch_burst":      p.DispatchBurst,
				"prefix":              p.Prefix,
				"preset":              p.Preset,
				"disabled":            p.Disabled,
				"session":             p.Session,
				"rotation":            p.Rotation,
				"subscription":        p.Subscription,
				"auth_type":           p.Auth.Type,
				"adaptive_thinking":   p.AdaptiveThinking, "inject_cache_control": p.InjectCacheControl,
				"zcode_signing":       p.ZcodeSigning,
				"start_plan":          p.StartPlan,
				"extra_headers":       p.ExtraHeaders, "body_overrides": p.BodyOverrides,
				"body_overrides_mode": p.BodyOverridesMode,
				"headers_timeout_s":   p.HeadersTimeoutS,
				"skip_when_exhausted": p.SkipWhenExhausted,
				"connections":         conns,
				"accounts":            oauthAccountStates(p, s.Proxy.Pool),
			})
		}
		writeJSON(map[string]any{"providers": out})
	case path == "zai/login" && r.Method == "POST":
		s.handleZaiLoginStart(w, r)
	case path == "zai/login/poll" && r.Method == "GET":
		s.handleZaiLoginPoll(w, r)
	case path == "openai/codex/login" && r.Method == "POST":
		s.handleCodexLoginStart(w, r)
	case path == "openai/codex/login/poll" && r.Method == "GET":
		s.handleCodexLoginPoll(w, r)
	case strings.HasPrefix(path, "providers/") && strings.Contains(path, "/accounts/") && r.Method == "PUT":
		s.handleAccountMutate(w, r, strings.TrimPrefix(path, "providers/"), false)
	case strings.HasPrefix(path, "providers/") && strings.Contains(path, "/accounts/") && r.Method == "DELETE":
		s.handleAccountMutate(w, r, strings.TrimPrefix(path, "providers/"), true)
	case path == "quota" && r.Method == "GET":
		s.handleQuota(w, r)
	case path == "live" && r.Method == "GET":
		s.serveLive(w, r)
	case path == "keys" && r.Method == "POST":
		var req struct {
			Name       string   `json:"name"`
			Allow      []string `json:"allow"`
			RPM        int      `json:"rpm"`
			Usage      *bool    `json:"usage"`
			MonthlyUSD *float64 `json:"monthly_usd"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req) != nil || req.Name == "" {
			http.Error(w, "name required", 400)
			return
		}
		if req.MonthlyUSD != nil && *req.MonthlyUSD < 0 {
			http.Error(w, "monthly_usd must be >= 0", 400)
			return
		}
		raw := config.GenKey()
		if !s.mutate(w, func(c *config.Config) error {
			for _, k := range c.Keys {
				if k.Name == req.Name {
					return fmt.Errorf("key %q already exists", req.Name)
				}
			}
			allow := req.Allow
			if len(allow) == 0 {
				allow = []string{"*"}
			}
			monthlyUSD := 0.0
			if req.MonthlyUSD != nil {
				monthlyUSD = *req.MonthlyUSD
			}
			c.Keys = append(c.Keys, &config.Key{
				Key: raw, Name: req.Name, Allow: allow, RPM: req.RPM, Usage: req.Usage,
				MonthlyUSD: monthlyUSD,
				CreatedAt:  time.Now().UnixMilli(), // unix ms, same unit as request ts
			})
			return nil
		}) {
			return
		}
		// the raw key is shown exactly once, in this response
		writeJSON(map[string]any{"ok": true, "key": raw})
	case strings.HasPrefix(path, "keys/") && r.Method == "PUT":
		// edit a key: {name?, allow?, rpm?, usage?, monthly_usd?, key?} — nil
		// pointers keep stored values; a non-empty key rotates the secret in place
		name := strings.TrimPrefix(path, "keys/")
		var req struct {
			Name       *string   `json:"name"`
			Allow      *[]string `json:"allow"`
			RPM        *int      `json:"rpm"`
			Usage      *bool     `json:"usage"`
			MonthlyUSD *float64  `json:"monthly_usd"` // 0 = lift the cap (unlimited)
			Key        *string   `json:"key"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req) != nil {
			http.Error(w, "bad json", 400)
			return
		}
		if req.MonthlyUSD != nil && *req.MonthlyUSD < 0 {
			http.Error(w, "monthly_usd must be >= 0", 400)
			return
		}
		if !s.mutate(w, func(c *config.Config) error {
			for _, k := range c.Keys {
				if k.Name != name {
					continue
				}
				if req.Name != nil && *req.Name != "" && *req.Name != name {
					for _, other := range c.Keys {
						if other.Name == *req.Name {
							return fmt.Errorf("key %q already exists", *req.Name)
						}
					}
					k.Name = *req.Name
				}
				if req.Allow != nil {
					k.Allow = *req.Allow
					if len(k.Allow) == 0 {
						k.Allow = []string{"*"}
					}
				}
				if req.RPM != nil {
					k.RPM = *req.RPM
				}
				if req.Usage != nil {
					k.Usage = req.Usage
				}
				if req.MonthlyUSD != nil {
					k.MonthlyUSD = *req.MonthlyUSD
				}
				if req.Key != nil && *req.Key != "" {
					k.Key = *req.Key                     // rotation; empty string keeps the stored secret
					k.CreatedAt = time.Now().UnixMilli() // the new credential starts its own clock
				}
				return nil
			}
			return fmt.Errorf("no key named %q", name)
		}) {
			return
		}
		// history follows the key: without this, renaming blanks "last used"
		// and splits Usage into two buckets. Best-effort — a DB hiccup must
		// not fail an otherwise-saved config edit.
		if req.Name != nil && *req.Name != "" && *req.Name != name {
			if err := s.Store.RenameKey(name, *req.Name); err != nil {
				fmt.Printf("keys: re-attribute history %q → %q: %v\n", name, *req.Name, err)
			}
			s.budgetInvalidate(name) // the cached spend belongs to the old name
		}
		writeJSON(map[string]any{"ok": true})
	case strings.HasPrefix(path, "keys/") && r.Method == "DELETE":
		name := strings.TrimPrefix(path, "keys/")
		if !s.mutate(w, func(c *config.Config) error {
			for i, k := range c.Keys {
				if k.Name == name {
					c.Keys = append(c.Keys[:i], c.Keys[i+1:]...)
					return nil
				}
			}
			return fmt.Errorf("no key named %q", name)
		}) {
			return
		}
		s.budgetInvalidate(name) // a later key reusing the name starts from a fresh read
		writeJSON(map[string]any{"ok": true})
	case path == "playground" && r.Method == "POST":
		var req struct {
			Provider  string `json:"provider"`
			Model     string `json:"model"`
			Prompt    string `json:"prompt"`
			MaxTokens int    `json:"max_tokens"`
			KeyIndex  int    `json:"key_index"`
			Messages  []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req) != nil ||
			req.Provider == "" || req.Model == "" || (req.Prompt == "" && len(req.Messages) == 0) {
			http.Error(w, "provider, model and prompt (or messages) are required", 400)
			return
		}
		// 400 (not Probe's 502) when the key index doesn't exist — the client
		// picked the key, so it's a bad request, not an upstream failure.
		// Omitted key_index (0) hits the first key like before; negative → first.
		if pv := providerByName(s.Proxy.Reg.Config().Providers, req.Provider); pv != nil {
			if pv.Wire == proxy.WireClassifier {
				http.Error(w, "classifier models are decision models — they don't answer chat probes", 400)
				return
			}
			if n := len(pv.Auth.Keys); pv.Auth.Type == "oauth" {
				// oauth providers index their ENABLED accounts (Probe's rule)
				n = 0
				for _, a := range pv.Auth.OAuth {
					if !a.Disabled {
						n++
					}
				}
				if n > 0 && req.KeyIndex >= n {
					http.Error(w, "account index out of range", 400)
					return
				}
			} else if n > 0 && req.KeyIndex >= n {
				http.Error(w, "key index out of range", 400)
				return
			}
		}
		msgs := make([]proxy.ChatMessage, len(req.Messages))
		for i, m := range req.Messages {
			msgs[i] = proxy.ChatMessage{Role: m.Role, Content: m.Content}
		}
		if len(msgs) == 0 {
			msgs = []proxy.ChatMessage{{Role: "user", Content: req.Prompt}}
		}
		res, err := s.Proxy.Probe(r.Context(), req.Provider, req.Model, msgs, req.MaxTokens, req.KeyIndex)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		writeJSON(res)
	case path == "routable" && r.Method == "GET":
		// every model id an inbound key's allow list can match — the picker
		// source for the key dialogs. Chat ids (combos, route aliases, provider
		// curated ids) + decision ids, exactly what /v1/models and
		// /v1/systemone/models advertise.
		type routableModel struct {
			ID     string `json:"id"`
			Family string `json:"family"`
		}
		out := make([]routableModel, 0, 16)
		for _, id := range s.Proxy.Reg.Models() {
			out = append(out, routableModel{ID: id, Family: "chat"})
		}
		for _, d := range s.decisionModelIDs() {
			out = append(out, routableModel{ID: d.ID, Family: "decision"})
		}
		writeJSON(map[string]any{"models": out})
	case path == "catalog" && r.Method == "GET":
		// aggregate model catalog across every enabled provider, deduped by
		// canonical id; exposed=1 keeps only models some provider serves
		writeJSON(map[string]any{"models": s.catalogRows(r.Context(), q.Get("exposed") == "1")})
	case strings.HasPrefix(path, "providers/") && strings.HasSuffix(path, "/models") && r.Method == "GET":
		name := strings.TrimSuffix(strings.TrimPrefix(path, "providers/"), "/models")
		// ?refresh=1 busts the base_url catalog cache — the dashboard refresh
		// button must fetch upstream, not re-serve the 1h-cached entry
		models, err := s.catalog(r.Context(), name, q.Get("refresh") == "1")
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		writeJSON(map[string]any{"models": models})
	case strings.HasPrefix(path, "providers/") && strings.HasSuffix(path, "/keys") && r.Method == "POST":
		name := strings.TrimSuffix(strings.TrimPrefix(path, "providers/"), "/keys")
		var req struct {
			Key   string `json:"key"`
			Label string `json:"label"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req) != nil || req.Key == "" {
			http.Error(w, "key required", 400)
			return
		}
		if !s.mutate(w, func(c *config.Config) error {
			for _, x := range c.Providers {
				if x.Name == name {
					for _, k := range x.Auth.Keys {
						if k == req.Key {
							return fmt.Errorf("key already present")
						}
					}
					x.Auth.Keys = append(x.Auth.Keys, req.Key)
					// keep KeyLabels index-aligned with Keys even when earlier
					// keys were unlabeled: pad, then append this label
					for len(x.Auth.KeyLabels) < len(x.Auth.Keys)-1 {
						x.Auth.KeyLabels = append(x.Auth.KeyLabels, "")
					}
					x.Auth.KeyLabels = append(x.Auth.KeyLabels, req.Label)
					return nil
				}
			}
			return fmt.Errorf("no provider named %q", name)
		}) {
			return
		}
		s.invalidateQuotaReport()
		writeJSON(map[string]any{"ok": true})
	case strings.HasPrefix(path, "providers/") && strings.Contains(path, "/keys/") && r.Method == "DELETE":
		rest := strings.TrimPrefix(path, "providers/")
		slash := strings.Index(rest, "/keys/")
		name, idxStr := rest[:slash], rest[slash+len("/keys/"):]
		// index-addressed (not suffix): two keys may share a 6-char tail and
		// each ✕ must remove the distinct key the user clicked. Order comes
		// from the same GET the UI rendered — admin-only, races acceptable.
		idx, err := strconv.Atoi(idxStr)
		if err != nil || idx < 0 {
			http.Error(w, "key index must be an integer", 400)
			return
		}
		if !s.mutate(w, func(c *config.Config) error {
			for _, x := range c.Providers {
				if x.Name == name {
					if idx >= len(x.Auth.Keys) {
						return fmt.Errorf("key index %d out of range (%d keys on %q)", idx, len(x.Auth.Keys), name)
					}
					x.Auth.Keys = append(x.Auth.Keys[:idx], x.Auth.Keys[idx+1:]...)
					// keep labels index-aligned with the keys they describe
					if idx < len(x.Auth.KeyLabels) {
						x.Auth.KeyLabels = append(x.Auth.KeyLabels[:idx], x.Auth.KeyLabels[idx+1:]...)
					}
					// ...and the per-connection disabled flags
					if idx < len(x.Auth.KeyDisabled) {
						x.Auth.KeyDisabled = append(x.Auth.KeyDisabled[:idx], x.Auth.KeyDisabled[idx+1:]...)
					}
					return nil
				}
			}
			return fmt.Errorf("no provider named %q", name)
		}) {
			return
		}
		s.invalidateQuotaReport()
		writeJSON(map[string]any{"ok": true})
	case strings.HasPrefix(path, "providers/") && strings.Contains(path, "/keys/") && r.Method == "PUT":
		// edit one stored connection: {label?, key?} — nil/empty keeps. Index-
		// addressed like DELETE (duplicate suffixes must target the right key).
		rest := strings.TrimPrefix(path, "providers/")
		slash := strings.Index(rest, "/keys/")
		name, idxStr := rest[:slash], rest[slash+len("/keys/"):]
		idx, err := strconv.Atoi(idxStr)
		if err != nil || idx < 0 {
			http.Error(w, "key index must be an integer", 400)
			return
		}
		var req struct {
			Key      *string `json:"key"`
			Label    *string `json:"label"`
			Disabled *bool   `json:"disabled"` // nil = keep stored per-connection enable state
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req) != nil {
			http.Error(w, "bad json", 400)
			return
		}
		if !s.mutate(w, func(c *config.Config) error {
			for _, x := range c.Providers {
				if x.Name == name {
					if idx >= len(x.Auth.Keys) {
						return fmt.Errorf("key index %d out of range (%d keys on %q)", idx, len(x.Auth.Keys), name)
					}
					if req.Key != nil && *req.Key != "" {
						for i, k := range x.Auth.Keys {
							if k == *req.Key && i != idx {
								return fmt.Errorf("key already present")
							}
						}
						x.Auth.Keys[idx] = *req.Key
					}
					if req.Label != nil {
						for len(x.Auth.KeyLabels) < idx+1 {
							x.Auth.KeyLabels = append(x.Auth.KeyLabels, "")
						}
						x.Auth.KeyLabels[idx] = *req.Label
					}
					if req.Disabled != nil {
						for len(x.Auth.KeyDisabled) < idx+1 {
							x.Auth.KeyDisabled = append(x.Auth.KeyDisabled, false)
						}
						x.Auth.KeyDisabled[idx] = *req.Disabled
					}
					return nil
				}
			}
			return fmt.Errorf("no provider named %q", name)
		}) {
			return
		}
		s.invalidateQuotaReport()
		writeJSON(map[string]any{"ok": true})
	case strings.HasPrefix(path, "providers/") && strings.HasSuffix(path, "/subscription") && r.Method == "PUT":
		// change the plan tier of one provider entry: {plan} — "" clears.
		// Dedicated endpoint so the dashboard never has to round-trip the full
		// providerForm (which would risk clobbering advanced fields).
		name := strings.TrimSuffix(strings.TrimPrefix(path, "providers/"), "/subscription")
		var req struct {
			Plan string `json:"plan"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req) != nil {
			http.Error(w, "bad json", 400)
			return
		}
		plan := strings.ToLower(strings.TrimSpace(req.Plan))
		if !config.ValidSubscription(plan) {
			http.Error(w, "plan must be empty, goat, pro, max, or free", 400)
			return
		}
		if !s.mutate(w, func(c *config.Config) error {
			for _, x := range c.Providers {
				if x.Name == name {
					x.Subscription = plan
					return nil
				}
			}
			return fmt.Errorf("no provider named %q", name)
		}) {
			return
		}
		writeJSON(map[string]any{"ok": true})
	case path == "providers" && r.Method == "POST":
		var f providerForm
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&f); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		p, err := f.provider()
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if !s.mutate(w, func(c *config.Config) error {
			for _, x := range c.Providers {
				if x.Name == p.Name {
					return fmt.Errorf("provider %q already exists", p.Name)
				}
			}
			c.Providers = append(c.Providers, p)
			return nil
		}) {
			return
		}
		writeJSON(map[string]any{"ok": true})
	case strings.HasPrefix(path, "providers/") && r.Method == "PUT":
		name := strings.TrimPrefix(path, "providers/")
		var f providerForm
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&f); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		p, err := f.provider()
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		p.Name = name
		if !s.mutate(w, func(c *config.Config) error {
			for i, x := range c.Providers {
				if x.Name == name {
					// the form covers a subset; preserve advanced fields it can't express
					if f.Keys == nil {
						p.Auth.Keys = x.Auth.Keys
					}
					if f.KeyLabels == nil {
						p.Auth.KeyLabels = x.Auth.KeyLabels // survive key edits unless explicitly sent
					}
					if f.KeyDisabled == nil {
						p.Auth.KeyDisabled = x.Auth.KeyDisabled // omitted (model toggles etc.) keeps per-connection flags
					}
					if f.Prefix == nil {
						p.Prefix = x.Prefix // omitted field keeps the stored prefix
					}
					if f.Session == nil {
						p.Session = x.Session // omitted field keeps the stored session headers
					}
					if f.Rotation == nil {
						p.Rotation = x.Rotation // omitted field keeps the stored rotation
					}
					if f.Subscription == nil {
						p.Subscription = x.Subscription // omitted field keeps the stored subscription
					}
					if f.Preset == "" {
						p.Preset = x.Preset
					}
					if f.Disabled == nil {
						p.Disabled = x.Disabled // omitted field keeps the stored state
					} else {
						p.Disabled = *f.Disabled // registry toggle sends it explicitly
					}
					if f.ExtraHeaders != nil {
						p.ExtraHeaders = f.ExtraHeaders // form can express these now
					} else {
						p.ExtraHeaders = x.ExtraHeaders // omitted keeps stored
					}
					if f.BodyOverrides != nil {
						p.BodyOverrides = f.BodyOverrides
					} else {
						p.BodyOverrides = x.BodyOverrides
					}
					if f.DispatchIntervalMS != nil {
						p.DispatchIntervalMS = *f.DispatchIntervalMS
					} else {
						p.DispatchIntervalMS = x.DispatchIntervalMS
					}
					if f.DispatchBurst != nil {
						p.DispatchBurst = *f.DispatchBurst
					} else {
						p.DispatchBurst = x.DispatchBurst
					}
					if f.AdaptiveThinking != nil {
						p.AdaptiveThinking = *f.AdaptiveThinking
					} else {
						p.AdaptiveThinking = x.AdaptiveThinking
					}
					if f.InjectCacheControl != nil {
						p.InjectCacheControl = *f.InjectCacheControl
					} else {
						p.InjectCacheControl = x.InjectCacheControl
					}
					if f.ZcodeSigning != nil {
						p.ZcodeSigning = *f.ZcodeSigning
					} else {
						p.ZcodeSigning = x.ZcodeSigning
					}
					if f.StartPlan != nil {
						p.StartPlan = *f.StartPlan
					} else {
						p.StartPlan = x.StartPlan
					}
					if f.ProxyURL == nil {
						p.ProxyURL = x.ProxyURL
					}
					if f.BodyOverridesMode == nil {
						p.BodyOverridesMode = x.BodyOverridesMode
					}
					if f.SkipWhenExhausted == nil {
						p.SkipWhenExhausted = x.SkipWhenExhausted
					}
					if f.HeadersTimeoutS == nil {
						p.HeadersTimeoutS = x.HeadersTimeoutS
					}
					p.Auth.Type = x.Auth.Type // form is static-only; never downgrade oauth
					p.Auth.OAuth = x.Auth.OAuth
					p.ModelMap = x.ModelMap
					c.Providers[i] = p
					return nil
				}
			}
			return fmt.Errorf("no provider named %q", name)
		}) {
			return
		}
		writeJSON(map[string]any{"ok": true})
	case strings.HasPrefix(path, "providers/") && r.Method == "DELETE":
		name := strings.TrimPrefix(path, "providers/")
		if !s.mutate(w, func(c *config.Config) error {
			kept := c.Providers[:0]
			for _, x := range c.Providers {
				if x.Name != name {
					kept = append(kept, x)
				}
			}
			if len(kept) == len(c.Providers) {
				return fmt.Errorf("no provider named %q", name)
			}
			c.Providers = kept
			s.invalidateQuotaReport()
			// scrub routes that pointed at the removed provider — weights stay
			// index-aligned with the chain so a weighted-rr route survives
			routes := c.Routes[:0]
			for _, rt := range c.Routes {
				chain := rt.Chain[:0]
				weights := rt.Weights[:0]
				for i, n := range rt.Chain {
					if n != name {
						chain = append(chain, n)
						if i < len(rt.Weights) {
							weights = append(weights, rt.Weights[i])
						}
					}
				}
				if len(chain) > 0 {
					rt.Chain = chain
					if len(rt.Weights) > 0 {
						rt.Weights = weights
					}
					routes = append(routes, rt)
				}
			}
			c.Routes = routes
			// scrub combo members on the removed provider; combos are single-model
			// pools, so a member gone = combo gone when it was the last one
			combos := c.Combos[:0]
			for _, cb := range c.Combos {
				members := cb.Members[:0]
				for _, m := range cb.Members {
					if m.Provider != name {
						members = append(members, m)
					}
				}
				if len(members) > 0 {
					cb.Members = members
					if cb.Strategy == "adaptive" && len(members) == 1 {
						cb.Strategy = "priority"
					}
					combos = append(combos, cb)
				}
			}
			c.Combos = combos
			return nil
		}) {
			return
		}
		writeJSON(map[string]any{"ok": true})
	case path == "reload" && r.Method == "POST":
		if err := s.Reload(); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(map[string]any{"ok": true})
	case path == "config" && r.Method == "GET":
		cfg := s.Proxy.Reg.Config()
		// redacted view: never serialize AuthConf (keys/tokens) to the client
		provs := make([]map[string]any, 0, len(cfg.Providers))
		for _, p := range cfg.Providers {
			provs = append(provs, map[string]any{
				"name": p.Name, "wire": p.Wire, "base_url": p.BaseURL,
				"models": nonNil(p.Models), "auth_type": p.Auth.Type,
				"num_keys": len(p.Auth.Keys), "num_accounts": len(p.Auth.OAuth),
				"session":              p.Session,
				"dispatch_interval_ms": p.DispatchIntervalMS,
				"dispatch_burst":       p.DispatchBurst,
				"adaptive_thinking":    p.AdaptiveThinking,
				"inject_cache_control": p.InjectCacheControl,
				"zcode_signing":        p.ZcodeSigning,
				"start_plan":           p.StartPlan,
			})
		}
		writeJSON(map[string]any{
			"listen": cfg.Listen, "db_path": cfg.DBPath,
			"retention_days": cfg.RetentionDays,
			"routing":        cfg.Routing,
			"sso":            s.redactedSSO(r),
			"providers":      provs, "routes": cfg.Routes,
		})
	case path == "sso" && r.Method == "PUT":
		s.handleSSOSave(w, r)
	case path == "sso/test" && r.Method == "POST":
		s.handleSSOTest(w, r)
	case path == "retention" && r.Method == "PUT":
		// request-history retention: {"days": N}; 0 = keep forever
		var in struct {
			Days int `json:"days"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		if !s.mutate(w, func(c *config.Config) error {
			c.RetentionDays = in.Days
			return nil
		}) {
			return
		}
		writeJSON(map[string]any{"ok": true})
	case path == "routes" && r.Method == "PUT":
		// replaces the whole routes list: [{match, chain, strategy, weights}]
		var routes []*config.Route
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&routes); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		if !s.mutate(w, func(c *config.Config) error {
			c.Routes = routes
			return nil
		}) {
			return
		}
		writeJSON(map[string]any{"ok": true})
	case path == "combos" && r.Method == "GET":
		out := make([]*config.Combo, 0, len(s.Proxy.Reg.Config().Combos))
		out = append(out, s.Proxy.Reg.Config().Combos...)
		writeJSON(map[string]any{"combos": out})
	case path == "combos" && r.Method == "PUT":
		// replaces the whole combos list: [{name, model, strategy, members}]
		var combos []*config.Combo
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&combos); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		if !s.mutate(w, func(c *config.Config) error {
			c.Combos = combos
			return nil
		}) {
			return
		}
		writeJSON(map[string]any{"ok": true})
	case path == "combos/usage" && r.Method == "GET":
		hours, _ := strconv.Atoi(q.Get("hours"))
		if hours <= 0 {
			hours = 24
		}
		rows, err := s.Store.ComboUsageSince(time.Duration(hours) * time.Hour)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(map[string]any{"usage": rows})
	case path == "cooldowns" && r.Method == "GET":
		var out []provider.CooldownEntry
		if s.Proxy.Cd != nil {
			out = s.Proxy.Cd.Snapshot()
		}
		if out == nil {
			out = []provider.CooldownEntry{}
		}
		writeJSON(out)
	case path == "routing" && r.Method == "PUT":
		// global routing defaults: {strategy, rotation}; "" = built-in default
		var in config.Routing
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		if !s.mutate(w, func(c *config.Config) error {
			if in.Affinity == nil {
				in.Affinity = c.Routing.Affinity
			}
			c.Routing = in
			return nil
		}) {
			return
		}
		writeJSON(map[string]any{"ok": true})
	default:
		http.NotFound(w, r)
	}
}

// cacheSaved fills sum.CacheSavedUSD: cached input priced at the full input
// rate minus what the cache actually charged, per model, using the same
// config.Cost the proxy bills with. Estimate by definition — models without a
// price entry contribute nothing.
func (s *Server) cacheSaved(sum *store.Summary, d time.Duration) {
	if s.Proxy == nil || !s.Proxy.HasCost() {
		return
	}
	// light token-only query — BreakdownBy would run the O(n²) TTFT percentile
	// pass on every polled summary
	rows, err := s.Store.CacheTokensByModel(d)
	if err != nil {
		return
	}
	var saved float64
	for _, b := range rows {
		c := s.Proxy.CostFor(b.Model)
		saved += float64(b.CacheRead)/1e6*max(0, c.Input-c.CacheRead) +
			float64(b.CacheWrite)/1e6*max(0, c.Input-c.CacheWrite)
	}
	sum.CacheSavedUSD = saved
}

func suffix(k string) string {
	if len(k) > 6 {
		return "…" + k[len(k)-6:]
	}
	return k
}

// keyID is a stable 32-hex reference handle for an inbound key, shown in the
// dashboard (never the key itself). Derived, not stored: rename keeps it, key
// rotation changes it — it identifies the credential instance.
func keyID(k string) string {
	h := sha256.Sum256([]byte(k))
	return hex.EncodeToString(h[:16])
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// mutate persists a config change: fresh copy from disk -> fn -> save -> reload.
// Returns false (and writes the HTTP error) on any failure.
func (s *Server) mutate(w http.ResponseWriter, fn func(*config.Config) error) bool {
	if s.ConfigPath == "" {
		http.Error(w, "started without a config file; edits disabled", 400)
		return false
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	cfg, err := config.Load(s.ConfigPath)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return false
	}
	if err := fn(cfg); err != nil {
		http.Error(w, err.Error(), 400)
		return false
	}
	if err := cfg.Validate(); err != nil {
		http.Error(w, err.Error(), 400)
		return false
	}
	if err := cfg.Save(s.ConfigPath); err != nil {
		http.Error(w, err.Error(), 500)
		return false
	}
	if err := s.reloadLocked(); err != nil {
		http.Error(w, err.Error(), 500)
		return false
	}
	return true
}

// providerForm is the dashboard-editable subset of a provider.
type providerForm struct {
	Name               string            `json:"name"`
	Wire               string            `json:"wire"`
	BaseURL            string            `json:"base_url"`
	ProxyURL           *string           `json:"proxy_url"`
	Models             []string          `json:"models"`
	Keys               []string          `json:"keys"`
	KeyLabels          []string          `json:"keyLabels"`
	KeyDisabled        []bool            `json:"keyDisabled"`  // index-aligned with Keys; nil = keep stored
	Prefix             *string           `json:"prefix"`       // nil = omitted (keep stored); "" = none; else routing prefix
	Session            *string           `json:"session"`      // nil = omitted (keep stored); "" = none; "opencode" = session headers
	Rotation           *string           `json:"rotation"`     // nil = omitted (keep stored); first | round_robin
	Subscription       *string           `json:"subscription"` // nil = omitted (keep stored); "" = none; goat|pro|max|free
	Preset             string            `json:"preset"`
	Disabled           *bool             `json:"disabled"`             // nil = omitted (keep stored)
	DispatchIntervalMS *int              `json:"dispatch_interval_ms"` // nil = omitted (keep stored)
	DispatchBurst      *int              `json:"dispatch_burst"`       // nil = omitted (keep stored)
	AdaptiveThinking   *bool             `json:"adaptive_thinking"`    // nil = omitted (keep stored)
	InjectCacheControl *bool             `json:"inject_cache_control"` // nil = omitted (keep stored)
	ZcodeSigning       *bool             `json:"zcode_signing"`        // nil = omitted (keep stored)
	StartPlan          *bool             `json:"start_plan"`           // nil = omitted (keep stored)
	ExtraHeaders       map[string]string `json:"extra_headers"`        // nil = omitted (keep stored on update)
	BodyOverrides      map[string]any    `json:"body_overrides"`       // nil = omitted (keep stored on update)
	BodyOverridesMode  *string           `json:"body_overrides_mode"`  // nil = omitted (keep stored)
	HeadersTimeoutS    *int              `json:"headers_timeout_s"`    // nil = omitted (keep stored)
	SkipWhenExhausted  *bool             `json:"skip_when_exhausted"`  // nil = omitted (keep stored)
}

func derefBool(p *bool) bool { return p != nil && *p }
func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func (f providerForm) provider() (*config.Provider, error) {
	if f.Wire != "openai" && f.Wire != "anthropic" && f.Wire != "responses" && f.Wire != "classifier" && f.Wire != "gemini" {
		return nil, fmt.Errorf("wire must be openai, anthropic, responses, classifier, or gemini")
	}
	u, err := url.Parse(f.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("base_url must be an http(s) URL")
	}
	prefix := ""
	if f.Prefix != nil {
		prefix = strings.ToLower(strings.TrimSpace(*f.Prefix))
		if prefix != "" && !config.ValidPrefix(prefix) {
			return nil, fmt.Errorf("prefix must be 1-12 lowercase letters, digits or hyphens")
		}
	}
	session := ""
	if f.Session != nil {
		session = *f.Session
		if session != "" && session != "opencode" {
			return nil, fmt.Errorf("session must be empty or opencode")
		}
	}
	rotation := ""
	if f.Rotation != nil {
		rotation = *f.Rotation
		if rotation != "" && rotation != "first" && rotation != "round_robin" {
			return nil, fmt.Errorf("rotation must be first or round_robin")
		}
	}
	subscription := ""
	if f.Subscription != nil {
		subscription = strings.ToLower(strings.TrimSpace(*f.Subscription))
		if !config.ValidSubscription(subscription) {
			return nil, fmt.Errorf("subscription must be empty, goat, pro, max, or free")
		}
	}
	disabled := false
	if f.Disabled != nil {
		disabled = *f.Disabled
	}
	return &config.Provider{
		Name:               f.Name,
		Prefix:             prefix,
		Wire:               f.Wire,
		BaseURL:            f.BaseURL,
		ProxyURL:           derefStr(f.ProxyURL),
		Auth:               config.AuthConf{Type: "static", Keys: f.Keys, KeyLabels: f.KeyLabels, KeyDisabled: f.KeyDisabled},
		Models:             f.Models,
		Session:            session,
		Preset:             f.Preset,
		Rotation:           rotation,
		Subscription:       subscription,
		Disabled:           disabled,
		DispatchIntervalMS: derefInt(f.DispatchIntervalMS),
		DispatchBurst:      derefInt(f.DispatchBurst),
		AdaptiveThinking:   derefBool(f.AdaptiveThinking),
		InjectCacheControl: derefBool(f.InjectCacheControl),
		ZcodeSigning:       derefBool(f.ZcodeSigning),
		StartPlan:          derefBool(f.StartPlan),
		ExtraHeaders:       f.ExtraHeaders,
		BodyOverrides:      f.BodyOverrides,
		BodyOverridesMode:  derefStr(f.BodyOverridesMode),
		HeadersTimeoutS:    derefInt(f.HeadersTimeoutS),
		SkipWhenExhausted:  derefBool(f.SkipWhenExhausted),
	}, nil
}

func oauthAccountStates(p *config.Provider, pool *auth.OAuthPool) []map[string]any {
	states := pool.States(p.Name)
	out := make([]map[string]any, 0, len(p.Auth.OAuth))
	for _, a := range p.Auth.OAuth {
		st := states[a.Name] // zero value when the pool has no live state
		state := "seed"      // configured but never refreshed/used
		switch {
		case a.Disabled:
			state = "disabled"
		case st.Cooling:
			state = "cooldown"
		case st.Fresh:
			state = "ok"
		case st.LastError != "":
			state = "error"
		}
		out = append(out, map[string]any{
			"name": a.Name, "kind": a.Kind, "disabled": a.Disabled,
			"expires_at": a.ExpiresAt, "state": state, "last_error": st.LastError,
		})
	}
	return out
}

// handleAccountMutate toggles or removes one OAuth account on a provider.
// Path shape: providers/<name>/accounts/<account>. PUT {"disabled":bool};
// DELETE removes the account and its persisted token row so a deleted account
// cannot stay live in the pool until the next restart.
func (s *Server) handleAccountMutate(w http.ResponseWriter, r *http.Request, rest string, remove bool) {
	i := strings.Index(rest, "/accounts/")
	if i < 0 {
		http.Error(w, "bad path", 400)
		return
	}
	name, acct := rest[:i], rest[i+len("/accounts/"):]
	if u, err := url.PathUnescape(acct); err == nil {
		acct = u
	}
	var req struct {
		Disabled *bool `json:"disabled"` // PUT only; nil = keep stored
	}
	if !remove && json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req) != nil {
		http.Error(w, "bad json", 400)
		return
	}
	if !s.mutate(w, func(c *config.Config) error {
		for _, x := range c.Providers {
			if x.Name != name {
				continue
			}
			for i, a := range x.Auth.OAuth {
				if a.Name != acct {
					continue
				}
				if !remove {
					if req.Disabled != nil {
						a.Disabled = *req.Disabled
					}
					return nil
				}
				x.Auth.OAuth = append(x.Auth.OAuth[:i], x.Auth.OAuth[i+1:]...)
				return nil
			}
			return fmt.Errorf("no account %q on provider %q", acct, name)
		}
		return fmt.Errorf("no provider named %q", name)
	}) {
		return
	}
	if remove && s.Store != nil {
		// best-effort: the reload above already pruned the live pool entry, and
		// a failed delete only leaves an unreferenced row behind
		if err := s.Store.DeleteOAuth(name, acct); err != nil {
			fmt.Printf("accounts: delete tokens %s/%s: %v\n", name, acct, err)
		}
	}
	// a removed/disabled account must lose its usage row now, not next minute
	s.invalidateQuotaReport()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

// serveLive pushes active requests + rolling counters as SSE.
func (s *Server) serveLive(w http.ResponseWriter, r *http.Request) {
	f, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCh:
			return
		case <-tick.C:
			inflight, total := s.Proxy.Stats()
			payload, _ := json.Marshal(map[string]any{
				"active":   s.Proxy.Active.List(),
				"inflight": inflight, "total": total,
			})
			fmt.Fprintf(w, "data: %s\n\n", payload)
			if f != nil {
				f.Flush()
			}
		}
	}
}

func hasQuotaSource(providers []*config.Provider) bool {
	for _, pv := range providers {
		if pv != nil && quotaSource(pv.BaseURL) != "" {
			return true
		}
	}
	return false
}

// Reload re-reads the config file and hot-swaps registry + keys + SSO.
func (s *Server) Reload() error {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	return s.reloadLocked()
}

func (s *Server) reloadLocked() error {
	if s.ConfigPath == "" {
		return fmt.Errorf("reload unavailable: started without a config file")
	}
	cfg, err := config.Load(s.ConfigPath)
	if err != nil {
		fmt.Printf("reload failed: %v\n", err)
		return err
	}
	if s.Proxy != nil {
		if s.Proxy.Reg != nil {
			s.Proxy.Reg.Reload(cfg)
		}
		if s.Proxy.Pool != nil {
			s.Proxy.Pool.RegisterConfig(cfg)
		}
		s.Proxy.SetCost(cfg.CostFor)
		if hasQuotaSource(cfg.Providers) {
			s.Proxy.SetQuotaExhausted(quotaExhausted)
		} else {
			s.Proxy.SetQuotaExhausted(nil)
		}
		s.Proxy.PruneProxyClients(cfg.Providers)
	}
	if s.Keys != nil {
		s.Keys.Replace(cfg.Keys)
	}
	if s.syncAdminPass {
		s.adminMu.Lock()
		oldPass := s.adminPass
		s.adminPass = cfg.AdminPassword
		s.adminMu.Unlock()
		if oldPass != cfg.AdminPassword {
			s.revokeSessionsByType("password")
		}
	}
	s.ConfigureSSO(cfg.SSO)
	fmt.Printf("config reloaded (%d providers, %d keys)\n", len(cfg.Providers), len(cfg.Keys))
	return nil
}

// ---- static dashboard ----

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		path = "index.html"
	}
	b, err := web.Dist.ReadFile("dist/" + path)
	if err != nil {
		// SPA fallback
		b, err = web.Dist.ReadFile("dist/index.html")
		if err != nil {
			http.Error(w, "dashboard not built (run: npm --prefix web run build)", 404)
			return
		}
		path = "index.html"
	}
	switch {
	case strings.HasSuffix(path, ".js"):
		w.Header().Set("Content-Type", "text/javascript")
	case strings.HasSuffix(path, ".css"):
		w.Header().Set("Content-Type", "text/css")
	case strings.HasSuffix(path, ".html"):
		w.Header().Set("Content-Type", "text/html")
	case strings.HasSuffix(path, ".svg"):
		w.Header().Set("Content-Type", "image/svg+xml")
	case strings.HasSuffix(path, ".png"):
		w.Header().Set("Content-Type", "image/png")
	case strings.HasSuffix(path, ".ico"):
		w.Header().Set("Content-Type", "image/x-icon")
	case strings.HasSuffix(path, ".webp"):
		w.Header().Set("Content-Type", "image/webp")
	case strings.HasSuffix(path, ".woff2"):
		w.Header().Set("Content-Type", "font/woff2")
	}
	if strings.HasPrefix(path, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	w.Write(b)
}
