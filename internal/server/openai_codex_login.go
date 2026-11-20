package server

// OpenAI Codex (ChatGPT Plus/Pro) device-code login, server-mediated so it
// works on a dashboard the browser cannot callback into (remote host,
// container, no open port). Port of Pi's device flow
// (@earendil-works/pi-ai auth/oauth/openai-codex.ts):
//
//	POST /api/accounts/deviceauth/usercode  → {device_auth_id, user_code, interval}
//	user opens https://auth.openai.com/codex/device and enters the code
//	POST /api/accounts/deviceauth/token     → {authorization_code, code_verifier}
//	POST /oauth/token (form-encoded)         → access/refresh tokens
//
// The browser never sees a token: the poll surface answers with status +
// account metadata only, and the tokens land in the pinned `openai-codex`
// provider's oauth account (plus the durable oauth_tokens row).
//
// Flow state lives in a bounded in-memory map with expiry, same lifecycle as
// the Z.ai login flows next door.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/bacnh85/yardmaster/internal/config"
)

const (
	codexAuthOrigin     = "https://auth.openai.com"
	codexClientID       = "app_EMoamEEZ73f0CkXaXp7hrann" // Codex CLI's public OAuth app
	codexDeviceRedirect = codexAuthOrigin + "/deviceauth/callback"
	// codexVerificationURI is where the user types the device code.
	codexVerificationURI = codexAuthOrigin + "/codex/device"
	codexDeviceFlowTTL   = 15 * time.Minute
	codexJWTClaimPath    = "https://api.openai.com/auth"

	// codexProviderName is the pinned provider the dashboard login writes to.
	// Base URL, wire and account kind are fixed server-side: an OAuth bearer
	// must never be attachable to an arbitrary user-supplied upstream.
	codexProviderName = "openai-codex"
	codexProviderBase = "https://chatgpt.com/backend-api/codex"
	codexAccountKind  = "codex"
	codexPreset       = "openai-codex"
	codexPrefix       = "ocx"
)

// CodexModels is the fallback Codex catalog, used only when live discovery
// (GET /codex/models, see codexCatalog in catalog.go) fails — the endpoint is
// account-scoped and needs a live bearer, so an expired token or an air-gapped
// host must still show a usable list. Keep in sync with web/src/presets.ts.
var CodexModels = []string{
	"gpt-6.2-sol", "gpt-6.2-astra",
	"gpt-6.1-terra", "gpt-6.1-sol",
	"gpt-6-astra", "gpt-6-luna", "gpt-6-sol",
	"gpt-5.6-luna", "gpt-5.6-sol", "gpt-5.6-terra",
}

// test seam: point the OAuth client at a stub (tests, never prod config).
var codexAuthOriginOverride string

func replaceCodexAuthOrigin(u string) func() {
	prev := codexAuthOriginOverride
	codexAuthOriginOverride = u
	return func() { codexAuthOriginOverride = prev }
}

func codexAuthBase() string {
	if codexAuthOriginOverride != "" {
		return codexAuthOriginOverride
	}
	return codexAuthOrigin
}

// codexFlow is one pending device login. Only the upstream device id and the
// user's account label are kept — no tokens exist yet.
type codexFlow struct {
	deviceAuthID string
	userCode     string
	label        string
	interval     int // seconds between polls, bumped on slow_down
	slowDowns    int
	expiresAt    time.Time
}

type codexFlowStore struct {
	mu    sync.Mutex
	flows map[string]codexFlow
}

var codexFlows = &codexFlowStore{flows: map[string]codexFlow{}}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return hex.EncodeToString(b)
}

// codexFlowMaxFlows bounds the map: an abandoned browser tab must not grow
// process memory without limit. Old flows are swept on every insert.
const codexFlowMaxFlows = 64

func (s *codexFlowStore) put(id string, f codexFlow) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, v := range s.flows {
		if now.After(v.expiresAt) {
			delete(s.flows, k)
		}
	}
	if len(s.flows) >= codexFlowMaxFlows {
		for k := range s.flows { // arbitrary victim: pending logins are cheap to restart
			delete(s.flows, k)
			break
		}
	}
	s.flows[id] = f
}

// get returns a live flow; expired flows are dropped on read.
func (s *codexFlowStore) get(id string) (codexFlow, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.flows[id]
	if !ok || time.Now().After(f.expiresAt) {
		delete(s.flows, id)
		return codexFlow{}, false
	}
	return f, true
}

func (s *codexFlowStore) bumpSlowDown(id string) codexFlow {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.flows[id]
	f.slowDowns++
	f.interval += 5 // RFC 8628 slow_down: add 5s to the interval
	s.flows[id] = f
	return f
}

func (s *codexFlowStore) drop(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.flows, id)
}

// codexAccountID extracts chatgpt_account_id from the access-token JWT
// payload. Returns "" for anything that is not a decodable JWT.
func codexAccountID(accessToken string) string {
	parts := strings.Split(accessToken, ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims map[string]any
	if json.Unmarshal(raw, &claims) != nil {
		return ""
	}
	auth, _ := claims[codexJWTClaimPath].(map[string]any)
	id, _ := auth["chatgpt_account_id"].(string)
	return id
}

// codexTokenResponse is the /oauth/token payload (both grants).
type codexTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// POST /admin/api/openai/codex/login — start a device flow. Body: {"label":"…"}.
// Answers the verification URL + user code; the label names the account row.
func (s *Server) handleCodexLoginStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Label string `json:"label"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in)
	label := strings.TrimSpace(in.Label)
	if label == "" {
		http.Error(w, "account label required", 400)
		return
	}
	if s.ConfigPath == "" {
		http.Error(w, "started without a config file; login disabled", 400)
		return
	}
	body, _ := json.Marshal(map[string]string{"client_id": codexClientID})
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		codexAuthBase()+"/api/accounts/deviceauth/usercode", strings.NewReader(string(body)))
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		http.Error(w, "codex login: "+err.Error(), 502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		msg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if resp.StatusCode == 404 {
			msg = "device-code login is not enabled for this server — use `yardmaster oauth import codex`"
		}
		http.Error(w, "codex login device code: "+msg, 502)
		return
	}
	var d struct {
		DeviceAuthID string          `json:"device_auth_id"`
		UserCode     string          `json:"user_code"`
		Interval     json.RawMessage `json:"interval"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d); err != nil ||
		d.DeviceAuthID == "" || d.UserCode == "" {
		http.Error(w, "codex login: invalid device code response", 502)
		return
	}
	interval := 5
	var iv int
	if json.Unmarshal(d.Interval, &iv) == nil && iv > 0 {
		interval = iv
	} else {
		var ivs string // upstream has shipped it as a string
		if json.Unmarshal(d.Interval, &ivs) == nil {
			if n, err := time.ParseDuration(strings.TrimSpace(ivs) + "s"); err == nil && n > 0 {
				interval = int(n.Seconds())
			}
		}
	}
	flowID := randHex(16)
	exp := time.Now().Add(codexDeviceFlowTTL)
	codexFlows.put(flowID, codexFlow{
		deviceAuthID: d.DeviceAuthID, userCode: d.UserCode, label: label,
		interval: interval, expiresAt: exp,
	})
	writeJSONBody(w, map[string]any{
		"flow_id":          flowID,
		"verification_uri": codexVerificationURI,
		"user_code":        d.UserCode,
		"expires_at":       exp.Unix(),
		"interval":         interval,
	})
}

// GET /admin/api/openai/codex/login/poll?flow_id=… — one poll round. The
// response never carries a token:
//
//	200 {status:"pending"} | {"status":"slow_down", interval} |
//	    {"status":"ready", account:{name, account_id}, provider:"openai-codex"} |
//	    {"status":"denied"|"expired"|"failed", error} | 404 unknown flow
func (s *Server) handleCodexLoginPoll(w http.ResponseWriter, r *http.Request) {
	flowID := r.URL.Query().Get("flow_id")
	flow, ok := codexFlows.get(flowID)
	if !ok {
		writeJSONBody(w, map[string]any{"status": "expired", "error": "login flow expired — start again"})
		return
	}
	payload, _ := json.Marshal(map[string]string{
		"device_auth_id": flow.deviceAuthID, "user_code": flow.userCode,
	})
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		codexAuthBase()+"/api/accounts/deviceauth/token", strings.NewReader(string(payload)))
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeJSONBody(w, map[string]any{"status": "pending"}) // transient — keep polling
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == 200:
		var d struct {
			AuthorizationCode string `json:"authorization_code"`
			CodeVerifier      string `json:"code_verifier"`
		}
		if json.Unmarshal(raw, &d) != nil || d.AuthorizationCode == "" || d.CodeVerifier == "" {
			codexFlows.drop(flowID)
			writeJSONBody(w, map[string]any{"status": "failed", "error": "codex login: malformed token response"})
			return
		}
		codexFlows.drop(flowID)
		s.completeCodexLogin(w, r, flow.label, d.AuthorizationCode, d.CodeVerifier)
		return
	case resp.StatusCode == 403 || resp.StatusCode == 404:
		writeJSONBody(w, map[string]any{"status": "pending"})
		return
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	switch env.Error.Code {
	case "deviceauth_authorization_pending", "authorization_pending":
		writeJSONBody(w, map[string]any{"status": "pending"})
	case "slow_down":
		f := codexFlows.bumpSlowDown(flowID)
		writeJSONBody(w, map[string]any{"status": "slow_down", "interval": f.interval})
	case "access_denied", "deviceauth_authorization_denied":
		codexFlows.drop(flowID)
		writeJSONBody(w, map[string]any{"status": "denied", "error": "authorization was denied in the browser"})
	case "expired_token", "deviceauth_expired":
		codexFlows.drop(flowID)
		writeJSONBody(w, map[string]any{"status": "expired", "error": "the code expired — start again"})
	default:
		codexFlows.drop(flowID)
		writeJSONBody(w, map[string]any{"status": "failed",
			"error": fmt.Sprintf("codex login failed (HTTP %d): %s", resp.StatusCode, truncate(string(raw), 200))})
	}
}

// completeCodexLogin exchanges the authorization code for tokens and persists
// the resulting account. Fails (status "failed") without leaking the token
// endpoint's body — it can echo credentials back.
func (s *Server) completeCodexLogin(w http.ResponseWriter, r *http.Request, label, code, verifier string) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {codexClientID},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {codexDeviceRedirect},
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		codexAuthBase()+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeJSONBody(w, map[string]any{"status": "failed", "error": "token exchange: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	var tok codexTokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tok); err != nil {
		writeJSONBody(w, map[string]any{"status": "failed", "error": "token exchange: malformed response"})
		return
	}
	if resp.StatusCode != 200 || tok.AccessToken == "" || tok.RefreshToken == "" {
		// never echo the body: it can contain a partial credential
		writeJSONBody(w, map[string]any{"status": "failed",
			"error": fmt.Sprintf("token exchange rejected (HTTP %d)%s", resp.StatusCode, codexErrHint(tok))})
		return
	}
	accountID := codexAccountID(tok.AccessToken)
	if accountID == "" {
		writeJSONBody(w, map[string]any{"status": "failed", "error": "access token carries no ChatGPT account id"})
		return
	}
	expiresAt := tok.ExpiresIn
	if expiresAt <= 0 {
		expiresAt = 3600
	}
	exp := time.Now().Add(time.Duration(expiresAt) * time.Second).Unix()

	if !s.mutate(w, func(c *config.Config) error {
		pv := providerByFieldName(c.Providers, codexProviderName)
		if pv == nil {
			pv = &config.Provider{
				Name:    codexProviderName,
				Prefix:  codexPrefix,
				BaseURL: codexProviderBase,
				Wire:    "responses",
				Preset:  codexPreset,
				Auth:    config.AuthConf{Type: "oauth"},
				Models:  append([]string(nil), CodexModels...),
			}
			c.Providers = append(c.Providers, pv)
		}
		// the pinned shape is not negotiable: an OAuth bearer must never ride an
		// arbitrary upstream, so a hand-edited entry is corrected here
		pv.Auth.Type = "oauth"
		pv.Wire = "responses"
		pv.BaseURL = codexProviderBase
		if pv.Preset == "" {
			pv.Preset = codexPreset
		}
		// one row per account: signing in again (same label) rotates that row's
		// tokens; the same ChatGPT account under a NEW label is refused rather
		// than pooled twice (account rename is deliberately out of scope — remove
		// and reconnect if the label needs to change)
		for _, a := range pv.Auth.OAuth {
			if a.AccountID == accountID && a.Name != label {
				return fmt.Errorf("this ChatGPT account is already connected as %q — remove that account first to relabel it", a.Name)
			}
			if a.Name != label {
				continue
			}
			// same label, different ChatGPT account: never silently repoint
			if a.AccountID != "" && a.AccountID != accountID {
				return fmt.Errorf("account %q already belongs to a different ChatGPT account — use a new label", label)
			}
			a.Kind = codexAccountKind
			a.RefreshTok, a.AccessTok, a.ExpiresAt = tok.RefreshToken, tok.AccessToken, exp
			a.AccountID, a.Disabled = accountID, false
			return nil
		}
		pv.Auth.OAuth = append(pv.Auth.OAuth, &config.OAuthAcct{
			Name: label, Kind: codexAccountKind,
			RefreshTok: tok.RefreshToken, AccessTok: tok.AccessToken,
			ExpiresAt: exp, AccountID: accountID,
		})
		return nil
	}) {
		return // mutate already wrote the error
	}
	// durable token row: the pool prefers it over the config seed, and it
	// carries rotations from here on
	if s.Store != nil {
		s.Store.SaveOAuth(codexProviderName, label, tok.AccessToken, tok.RefreshToken, exp*1000)
	}
	writeJSONBody(w, map[string]any{
		"status":   "ready",
		"provider": codexProviderName,
		"account":  map[string]any{"name": label, "account_id": accountID},
	})
}

// codexErrHint names a rejected grant without echoing the body (which can
// contain a credential fragment).
func codexErrHint(tok codexTokenResponse) string {
	switch {
	case tok.Error == "":
		return ""
	case tok.Error == "invalid_grant":
		return ": the authorization code was rejected or already used"
	default:
		return ": " + tok.Error
	}
}

func providerByFieldName(provs []*config.Provider, name string) *config.Provider {
	for _, p := range provs {
		if p.Name == name {
			return p
		}
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
