package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bacnh85/yardmaster/internal/auth"
	"github.com/bacnh85/yardmaster/internal/config"
	"github.com/bacnh85/yardmaster/internal/provider"
	"github.com/bacnh85/yardmaster/internal/proxy"
	"github.com/bacnh85/yardmaster/internal/store"
)

// codexJWT builds a fake access token whose payload carries the ChatGPT claims
// the account-id extractor reads.
func codexJWT(accountID string) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(
		`{"https://api.openai.com/auth":{"chatgpt_account_id":"` + accountID + `"}}`))
	return "eyJhbGciOiJSUzI1NiJ9." + payload + ".sig"
}

// codexStub fakes auth.openai.com: device usercode, device token poll, and the
// form-encoded token exchange. pollStatus/pollBody drive each poll round.
type codexStub struct {
	usercodeHits atomic.Int32
	tokenHits    atomic.Int32
	exchangeForm url.Values
	contentType  string
}

func newCodexStub(t *testing.T, s *codexStub, pollStatus int, pollBody, exchangeBody string, exchangeStatus int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/accounts/deviceauth/usercode", func(w http.ResponseWriter, r *http.Request) {
		s.usercodeHits.Add(1)
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		if body["client_id"] != codexClientID {
			t.Errorf("usercode client_id = %q", body["client_id"])
		}
		w.Header().Set("Content-Type", "application/json")
		// upstream ships interval as a string sometimes
		w.Write([]byte(`{"device_auth_id":"dev-1","user_code":"ABCD-1234","interval":"5"}`))
	})
	mux.HandleFunc("/api/accounts/deviceauth/token", func(w http.ResponseWriter, r *http.Request) {
		s.tokenHits.Add(1)
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		if body["device_auth_id"] != "dev-1" || body["user_code"] != "ABCD-1234" {
			t.Errorf("poll body: %v", body)
		}
		w.WriteHeader(pollStatus)
		w.Write([]byte(pollBody))
	})
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		s.exchangeForm = r.PostForm
		s.contentType = r.Header.Get("Content-Type")
		w.WriteHeader(exchangeStatus)
		w.Write([]byte(exchangeBody))
	})
	return httptest.NewServer(mux)
}

// codexTestServer wires an admin server over a real temp config file so the
// login can persist the pinned provider.
func codexTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := &config.Config{Providers: []*config.Provider{}}
	cfg.Defaults()
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	p := proxy.NewProxy(provider.New(loaded), st, nil)
	p.Version = "test"
	s := New(p, auth.NewKeyStore(nil), st, path, "pw", "test")
	return s, path
}

// TestCodexDeviceFlowPendingThenReady walks the whole dashboard login:
// start → pending poll → ready poll persists the pinned provider + account.
func TestCodexDeviceFlowPendingThenReady(t *testing.T) {
	s, path := codexTestServer(t)
	stub := &codexStub{}
	// first stub round: pending; a second stub serves the completed round
	pending := newCodexStub(t, stub, 403, "", "", 200)
	restore := replaceCodexAuthOrigin(pending.URL)
	defer restore()

	rec := httptest.NewRecorder()
	body := strings.NewReader(`{"label":"OCX me@example.com"}`)
	s.handleCodexLoginStart(rec, httptest.NewRequest("POST", "/admin/api/openai/codex/login", body))
	if rec.Code != 200 {
		t.Fatalf("start: HTTP %d %s", rec.Code, rec.Body.String())
	}
	var start struct {
		FlowID          string `json:"flow_id"`
		VerificationURI string `json:"verification_uri"`
		UserCode        string `json:"user_code"`
		Interval        int    `json:"interval"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &start); err != nil {
		t.Fatal(err)
	}
	if start.FlowID == "" || start.UserCode != "ABCD-1234" ||
		start.VerificationURI != "https://auth.openai.com/codex/device" || start.Interval != 5 {
		t.Fatalf("start payload: %+v", start)
	}
	// no token material may cross the wire at any point
	for _, leak := range []string{"access_token", "refresh_token", "eyJ"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Fatalf("start response leaks %q: %s", leak, rec.Body.String())
		}
	}

	rec = httptest.NewRecorder()
	s.handleCodexLoginPoll(rec, httptest.NewRequest("GET", "/admin/api/openai/codex/login/poll?flow_id="+start.FlowID, nil))
	if !strings.Contains(rec.Body.String(), `"status":"pending"`) {
		t.Fatalf("pending poll: %s", rec.Body.String())
	}

	// second round: the user finished in the browser
	doneStub := &codexStub{}
	done := newCodexStub(t, doneStub, 200, `{"authorization_code":"ac-1","code_verifier":"ver-1"}`,
		`{"access_token":"`+codexJWT("acct-42")+`","refresh_token":"rt-42","expires_in":3600}`, 200)
	defer done.Close()
	restore2 := replaceCodexAuthOrigin(done.URL)
	defer restore2()

	rec = httptest.NewRecorder()
	s.handleCodexLoginPoll(rec, httptest.NewRequest("GET", "/admin/api/openai/codex/login/poll?flow_id="+start.FlowID, nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"ready"`) {
		t.Fatalf("ready poll: HTTP %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "rt-42") || strings.Contains(rec.Body.String(), "eyJ") {
		t.Fatalf("poll response leaks a token: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"account_id":"acct-42"`) {
		t.Fatalf("poll response missing account metadata: %s", rec.Body.String())
	}

	// the flow is consumed: a repeat poll reports expiry, not another exchange
	rec = httptest.NewRecorder()
	s.handleCodexLoginPoll(rec, httptest.NewRequest("GET", "/admin/api/openai/codex/login/poll?flow_id="+start.FlowID, nil))
	if !strings.Contains(rec.Body.String(), `"status":"expired"`) {
		t.Fatalf("consumed flow should expire: %s", rec.Body.String())
	}

	// persisted: pinned provider shape + account, and the durable token row
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	var pv *config.Provider
	for _, p := range cfg.Providers {
		if p.Name == "openai-codex" {
			pv = p
		}
	}
	if pv == nil {
		t.Fatal("openai-codex provider not created")
	}
	if pv.Wire != "responses" || pv.BaseURL != "https://chatgpt.com/backend-api/codex" ||
		pv.Preset != "openai-codex" || pv.Prefix != "ocx" || pv.Auth.Type != "oauth" {
		t.Fatalf("pinned provider shape drifted: %+v", pv)
	}
	if len(pv.Auth.OAuth) != 1 || pv.Auth.OAuth[0].Name != "OCX me@example.com" ||
		pv.Auth.OAuth[0].AccountID != "acct-42" || pv.Auth.OAuth[0].Kind != "codex" {
		t.Fatalf("account row: %+v", pv.Auth.OAuth)
	}
	if _, rt, _ := s.Store.LoadOAuth("openai-codex", "OCX me@example.com"); rt != "rt-42" {
		t.Fatalf("tokens not persisted: %q", rt)
	}
	// the exchange used the form-encoded grant Codex expects
	if len(doneStub.exchangeForm["grant_type"]) == 0 || doneStub.exchangeForm["grant_type"][0] != "authorization_code" {
		t.Fatalf("exchange form: %v", doneStub.exchangeForm)
	}
}

// The token exchange must be form-encoded (Pi/OpenAI), not JSON.
func TestCodexTokenExchangeIsFormEncoded(t *testing.T) {
	s, path := codexTestServer(t)
	stub := &codexStub{}
	srv := newCodexStub(t, stub, 200, `{"authorization_code":"ac-1","code_verifier":"ver-1"}`,
		`{"access_token":"`+codexJWT("acct-9")+`","refresh_token":"rt-9","expires_in":1800}`, 200)
	defer srv.Close()
	restore := replaceCodexAuthOrigin(srv.URL)
	defer restore()

	rec := httptest.NewRecorder()
	s.handleCodexLoginStart(rec, httptest.NewRequest("POST", "/admin/api/openai/codex/login",
		strings.NewReader(`{"label":"main"}`)))
	var start struct {
		FlowID string `json:"flow_id"`
	}
	json.Unmarshal(rec.Body.Bytes(), &start)
	rec = httptest.NewRecorder()
	s.handleCodexLoginPoll(rec, httptest.NewRequest("GET", "/admin/api/openai/codex/login/poll?flow_id="+start.FlowID, nil))
	if !strings.Contains(rec.Body.String(), `"status":"ready"`) {
		t.Fatalf("poll: %s", rec.Body.String())
	}
	if stub.contentType != "application/x-www-form-urlencoded" {
		t.Fatalf("exchange content-type = %q", stub.contentType)
	}
	want := map[string]string{
		"grant_type": "authorization_code", "client_id": codexClientID,
		"code": "ac-1", "code_verifier": "ver-1",
		"redirect_uri": "https://auth.openai.com/deviceauth/callback",
	}
	for k, v := range want {
		if got := stub.exchangeForm.Get(k); got != v {
			t.Errorf("exchange %s = %q, want %q", k, got, v)
		}
	}
	cfg, _ := config.Load(path)
	if len(cfg.Providers) != 1 || cfg.Providers[0].Name != "openai-codex" {
		t.Fatalf("provider not persisted: %+v", cfg.Providers)
	}
}

// Re-signing in with the same label and the same ChatGPT account updates the
// existing row in place (rotated tokens), keeping one account.
func TestCodexLoginSameAccountUpdatesInPlace(t *testing.T) {
	s, path := codexTestServer(t)
	srv := newCodexStub(t, &codexStub{}, 200, `{"authorization_code":"ac-1","code_verifier":"v"}`,
		`{"access_token":"`+codexJWT("acct-7")+`","refresh_token":"rt-first","expires_in":3600}`, 200)
	defer srv.Close()
	restore := replaceCodexAuthOrigin(srv.URL)
	defer restore()

	login := func() {
		rec := httptest.NewRecorder()
		s.handleCodexLoginStart(rec, httptest.NewRequest("POST", "/admin/api/openai/codex/login",
			strings.NewReader(`{"label":"main"}`)))
		var start struct {
			FlowID string `json:"flow_id"`
		}
		json.Unmarshal(rec.Body.Bytes(), &start)
		rec = httptest.NewRecorder()
		s.handleCodexLoginPoll(rec, httptest.NewRequest("GET", "/admin/api/openai/codex/login/poll?flow_id="+start.FlowID, nil))
		if !strings.Contains(rec.Body.String(), `"status":"ready"`) {
			t.Fatalf("login: %s", rec.Body.String())
		}
	}
	login()
	login()
	cfg, _ := config.Load(path)
	if len(cfg.Providers) != 1 || len(cfg.Providers[0].Auth.OAuth) != 1 {
		t.Fatalf("re-login duplicated the account: %+v", cfg.Providers[0].Auth.OAuth)
	}
}

// Same label, DIFFERENT ChatGPT account: refuse instead of silently repointing
// the stored row (the user must pick a new label).
func TestCodexLoginLabelConflictRefused(t *testing.T) {
	s, path := codexTestServer(t)
	cfg, _ := config.Load(path)
	cfg.Providers = append(cfg.Providers, &config.Provider{
		Name: "openai-codex", Wire: "responses", BaseURL: "https://chatgpt.com/backend-api/codex",
		Preset: "openai-codex", Prefix: "ocx", Auth: config.AuthConf{Type: "oauth", OAuth: []*config.OAuthAcct{
			{Name: "main", Kind: "codex", RefreshTok: "rt-other", AccountID: "acct-OTHER"},
		}},
	})
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	srv := newCodexStub(t, &codexStub{}, 200, `{"authorization_code":"ac-1","code_verifier":"v"}`,
		`{"access_token":"`+codexJWT("acct-NEW")+`","refresh_token":"rt-new","expires_in":3600}`, 200)
	defer srv.Close()
	restore := replaceCodexAuthOrigin(srv.URL)
	defer restore()

	rec := httptest.NewRecorder()
	s.handleCodexLoginStart(rec, httptest.NewRequest("POST", "/admin/api/openai/codex/login",
		strings.NewReader(`{"label":"main"}`)))
	var start struct {
		FlowID string `json:"flow_id"`
	}
	json.Unmarshal(rec.Body.Bytes(), &start)
	rec = httptest.NewRecorder()
	s.handleCodexLoginPoll(rec, httptest.NewRequest("GET", "/admin/api/openai/codex/login/poll?flow_id="+start.FlowID, nil))
	if rec.Code == 200 {
		t.Fatalf("conflicting label should fail, got 200 %s", rec.Body.String())
	}
	after, _ := config.Load(path)
	if after.Providers[0].Auth.OAuth[0].AccountID != "acct-OTHER" {
		t.Fatalf("stored account was repointed: %+v", after.Providers[0].Auth.OAuth[0])
	}
}

// Denial, expiry, slow_down and malformed payloads each map to the documented
// admin statuses (never a 5xx, never a token).
func TestCodexLoginPollStatuses(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		wantStatus string
	}{
		{"denied", 400, `{"error":{"code":"access_denied"}}`, "denied"},
		{"expired", 400, `{"error":{"code":"expired_token"}}`, "expired"},
		{"pending by code", 400, `{"error":{"code":"deviceauth_authorization_pending"}}`, "pending"},
		{"slow down", 400, `{"error":{"code":"slow_down"}}`, "slow_down"},
		{"unknown error", 500, `{"error":"boom"}`, "failed"},
		{"malformed success", 200, `{"authorization_code":"only-code"}`, "failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, _ := codexTestServer(t)
			srv := newCodexStub(t, &codexStub{}, 200, `{}`, ``, 200)
			defer srv.Close()
			restore := replaceCodexAuthOrigin(srv.URL)
			defer restore()
			rec := httptest.NewRecorder()
			s.handleCodexLoginStart(rec, httptest.NewRequest("POST", "/admin/api/openai/codex/login",
				strings.NewReader(`{"label":"main"}`)))
			var start struct {
				FlowID string `json:"flow_id"`
			}
			json.Unmarshal(rec.Body.Bytes(), &start)

			pollSrv := newCodexStub(t, &codexStub{}, c.status, c.body, ``, 200)
			defer pollSrv.Close()
			restore2 := replaceCodexAuthOrigin(pollSrv.URL)
			defer restore2()
			rec = httptest.NewRecorder()
			s.handleCodexLoginPoll(rec, httptest.NewRequest("GET", "/admin/api/openai/codex/login/poll?flow_id="+start.FlowID, nil))
			if rec.Code != 200 {
				t.Fatalf("poll HTTP %d: %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"status":"`+c.wantStatus+`"`) {
				t.Fatalf("status: %s", rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "eyJ") {
				t.Fatalf("status response leaks a token: %s", rec.Body.String())
			}
		})
	}
}

// slow_down bumps the poll interval instead of failing the flow.
func TestCodexLoginSlowDownBumpsInterval(t *testing.T) {
	s, _ := codexTestServer(t)
	start := newCodexStub(t, &codexStub{}, 403, ``, ``, 200)
	defer start.Close()
	restore := replaceCodexAuthOrigin(start.URL)
	defer restore()
	rec := httptest.NewRecorder()
	s.handleCodexLoginStart(rec, httptest.NewRequest("POST", "/admin/api/openai/codex/login",
		strings.NewReader(`{"label":"main"}`)))
	var st struct {
		FlowID string `json:"flow_id"`
	}
	json.Unmarshal(rec.Body.Bytes(), &st)

	slow := newCodexStub(t, &codexStub{}, 400, `{"error":{"code":"slow_down"}}`, ``, 200)
	defer slow.Close()
	restore2 := replaceCodexAuthOrigin(slow.URL)
	defer restore2()
	rec = httptest.NewRecorder()
	s.handleCodexLoginPoll(rec, httptest.NewRequest("GET", "/admin/api/openai/codex/login/poll?flow_id="+st.FlowID, nil))
	var out struct {
		Status   string `json:"status"`
		Interval int    `json:"interval"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Status != "slow_down" || out.Interval != 10 {
		t.Fatalf("slow_down payload: %+v (5s base + 5s)", out)
	}
}

func TestCodexLoginStartRequiresLabel(t *testing.T) {
	s, _ := codexTestServer(t)
	rec := httptest.NewRecorder()
	s.handleCodexLoginStart(rec, httptest.NewRequest("POST", "/admin/api/openai/codex/login", strings.NewReader(`{}`)))
	if rec.Code != 400 {
		t.Fatalf("missing label should 400, got %d", rec.Code)
	}
}

func TestCodexLoginUnknownFlow(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Server{}).handleCodexLoginPoll(rec, httptest.NewRequest("GET", "/admin/api/openai/codex/login/poll?flow_id=nope", nil))
	if !strings.Contains(rec.Body.String(), `"status":"expired"`) {
		t.Fatalf("unknown flow: %s", rec.Body.String())
	}
}

func TestCodexAccountIDExtraction(t *testing.T) {
	cases := map[string]string{
		codexJWT("acct-1"):            "acct-1",
		"not-a-jwt":                   "",
		"a.b.c":                       "",
		"eyJhbGciOiJSUzI1NiJ9.!!.sig": "",
		"eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(`{}`)) + ".s": "",
	}
	for tok, want := range cases {
		if got := codexAccountID(tok); got != want {
			t.Errorf("codexAccountID(%q) = %q, want %q", tok, got, want)
		}
	}
}

// One row per ChatGPT account: reconnecting the SAME account under a new label
// is refused (account rename is out of scope — remove + reconnect instead),
// which keeps the pool from holding two rows for one subscription.
func TestCodexLoginSameAccountNewLabelRefused(t *testing.T) {
	s, path := codexTestServer(t)
	srv := newCodexStub(t, &codexStub{}, 200, `{"authorization_code":"ac-1","code_verifier":"v"}`,
		`{"access_token":"`+codexJWT("acct-same")+`","refresh_token":"rt","expires_in":3600}`, 200)
	defer srv.Close()
	restore := replaceCodexAuthOrigin(srv.URL)
	defer restore()

	login := func(label string) int {
		rec := httptest.NewRecorder()
		s.handleCodexLoginStart(rec, httptest.NewRequest("POST", "/admin/api/openai/codex/login",
			strings.NewReader(`{"label":"`+label+`"}`)))
		var start struct {
			FlowID string `json:"flow_id"`
		}
		json.Unmarshal(rec.Body.Bytes(), &start)
		rec = httptest.NewRecorder()
		s.handleCodexLoginPoll(rec, httptest.NewRequest("GET", "/admin/api/openai/codex/login/poll?flow_id="+start.FlowID, nil))
		return rec.Code
	}
	if code := login("main"); code != 200 {
		t.Fatalf("first login: %d", code)
	}
	if code := login("other-label"); code == 200 {
		t.Fatalf("same ChatGPT account under a new label must be refused")
	}
	cfg, _ := config.Load(path)
	if n := len(cfg.Providers[0].Auth.OAuth); n != 1 {
		t.Fatalf("account pooled twice: %d rows", n)
	}
}
