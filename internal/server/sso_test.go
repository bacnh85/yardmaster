package server

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacnh85/yardmaster/internal/auth"
	"github.com/bacnh85/yardmaster/internal/config"
	"github.com/bacnh85/yardmaster/internal/provider"
	"github.com/bacnh85/yardmaster/internal/proxy"
	"github.com/bacnh85/yardmaster/internal/store"
)

type mockOIDCIdP struct {
	server           *httptest.Server
	privKey          *rsa.PrivateKey
	kid              string
	requireSecret    bool
	expectedSecret   string
	expectedClientID string

	nextIDTokenClaims   map[string]any
	nextUserInfoClaims  map[string]any
	forceBadNonce       bool
	forceAuthorizeError string

	codes map[string]mockAuthCode
}

type mockAuthCode struct {
	clientID      string
	redirectURI   string
	nonce         string
	codeChallenge string
	challengeMeth string
	idClaims      map[string]any
	uiClaims      map[string]any
}

func newMockOIDCIdP(t *testing.T, clientID, clientSecret string, requireSecret bool) *mockOIDCIdP {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := &mockOIDCIdP{
		privKey:          priv,
		kid:              "test-key-1",
		requireSecret:    requireSecret,
		expectedSecret:   clientSecret,
		expectedClientID: clientID,
		codes:            map[string]mockAuthCode{},
		nextIDTokenClaims: map[string]any{
			"sub":            "user-1",
			"email":          "alice@example.com",
			"email_verified": true,
			"name":           "Alice Admin",
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                idp.server.URL,
			"authorization_endpoint":                idp.server.URL + "/authorize",
			"token_endpoint":                        idp.server.URL + "/token",
			"jwks_uri":                              idp.server.URL + "/jwks",
			"userinfo_endpoint":                     idp.server.URL + "/userinfo",
			"end_session_endpoint":                  idp.server.URL + "/logout",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		nBytes := idp.privKey.N.Bytes()
		eBytes := big.NewInt(int64(idp.privKey.E)).Bytes()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{
				{
					"kty": "RSA",
					"use": "sig",
					"alg": "RS256",
					"kid": idp.kid,
					"n":   base64.RawURLEncoding.EncodeToString(nBytes),
					"e":   base64.RawURLEncoding.EncodeToString(eBytes),
				},
			},
		})
	})
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		redir := q.Get("redirect_uri")
		state := q.Get("state")
		if idp.forceAuthorizeError != "" {
			u, _ := url.Parse(redir)
			vq := u.Query()
			vq.Set("error", idp.forceAuthorizeError)
			vq.Set("state", state)
			u.RawQuery = vq.Encode()
			http.Redirect(w, r, u.String(), http.StatusFound)
			return
		}
		code := randHex(8)
		idCopy := map[string]any{}
		for k, v := range idp.nextIDTokenClaims {
			idCopy[k] = v
		}
		var uiCopy map[string]any
		if idp.nextUserInfoClaims != nil {
			uiCopy = map[string]any{}
			for k, v := range idp.nextUserInfoClaims {
				uiCopy[k] = v
			}
		}
		idp.codes[code] = mockAuthCode{
			clientID:      q.Get("client_id"),
			redirectURI:   redir,
			nonce:         q.Get("nonce"),
			codeChallenge: q.Get("code_challenge"),
			challengeMeth: q.Get("code_challenge_method"),
			idClaims:      idCopy,
			uiClaims:      uiCopy,
		}
		u, _ := url.Parse(redir)
		vq := u.Query()
		vq.Set("code", code)
		vq.Set("state", state)
		u.RawQuery = vq.Encode()
		http.Redirect(w, r, u.String(), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", 400)
			return
		}
		cid := r.Form.Get("client_id")
		csec := r.Form.Get("client_secret")
		if u, p, ok := r.BasicAuth(); ok {
			if !idp.requireSecret {
				http.Error(w, "public client must not use Basic auth", 400)
				return
			}
			if cid == "" {
				cid = u
			}
			if csec == "" {
				csec = p
			}
		}
		if cid != idp.expectedClientID {
			http.Error(w, "bad client_id", 401)
			return
		}
		if idp.requireSecret && csec != idp.expectedSecret {
			http.Error(w, "bad client_secret", 401)
			return
		}
		code := r.Form.Get("code")
		entry, ok := idp.codes[code]
		if !ok {
			http.Error(w, "invalid_grant", 400)
			return
		}
		delete(idp.codes, code)
		if entry.redirectURI != r.Form.Get("redirect_uri") {
			http.Error(w, "redirect_uri mismatch", 400)
			return
		}
		if entry.challengeMeth != "S256" || entry.codeChallenge == "" {
			http.Error(w, "missing PKCE S256", 400)
			return
		}
		verifier := r.Form.Get("code_verifier")
		sum := sha256.Sum256([]byte(verifier))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != entry.codeChallenge {
			http.Error(w, "PKCE verifier mismatch", 400)
			return
		}

		now := time.Now()
		claims := map[string]any{
			"iss": idp.server.URL,
			"aud": entry.clientID,
			"iat": now.Unix(),
			"exp": now.Add(5 * time.Minute).Unix(),
		}
		for k, v := range entry.idClaims {
			claims[k] = v
		}
		if idp.forceBadNonce {
			claims["nonce"] = "wrong-nonce"
		} else {
			claims["nonce"] = entry.nonce
		}
		idTok := idp.signJWT(t, claims)
		accessTok := "at-" + randHex(8)
		if entry.uiClaims != nil {
			idp.codes["at:"+accessTok] = entry
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": accessTok,
			"token_type":   "Bearer",
			"expires_in":   300,
			"id_token":     idTok,
		})
	})
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		entry, ok := idp.codes["at:"+tok]
		if !ok || entry.uiClaims == nil {
			http.Error(w, "unauthorized", 401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(entry.uiClaims)
	})

	idp.server = httptest.NewServer(mux)
	t.Cleanup(idp.server.Close)
	return idp
}

func (idp *mockOIDCIdP) signJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdrJSON, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": idp.kid})
	payJSON, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(payJSON)
	h := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, idp.privKey, crypto.SHA256, h[:])
	if err != nil {
		t.Fatal(err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func newSSOTestServer(t *testing.T, ssoCfg *config.SSOConfig, withConfigFile bool) (*Server, *httptest.Server, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := &config.Config{
		Listen:        ":0",
		AdminPassword: "secretpw",
		DBPath:        filepath.Join(dir, "test.db"),
		SSO:           ssoCfg,
	}
	cfg.Defaults()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfgPath := ""
	if withConfigFile {
		cfgPath = filepath.Join(dir, "config.yaml")
		if err := cfg.Save(cfgPath); err != nil {
			t.Fatal(err)
		}
	}
	p := proxy.NewProxy(provider.New(cfg), st, cfg.CostFor)
	srv := New(p, auth.NewKeyStore(cfg.Keys), st, cfgPath, "secretpw", "test")
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, st, cfgPath
}

func noRedirectClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func performSSOFlow(t *testing.T, ymURL string, next string) (*http.Response, []*http.Cookie) {
	t.Helper()
	client := noRedirectClient()
	loginURL := ymURL + "/admin/auth/login"
	if next != "" {
		loginURL += "?next=" + url.QueryEscape(next)
	}
	resp1, err := client.Get(loginURL)
	if err != nil {
		t.Fatal(err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusFound {
		t.Fatalf("/admin/auth/login status = %d, want 302", resp1.StatusCode)
	}
	txCookies := resp1.Cookies()
	idpLoc := resp1.Header.Get("Location")

	resp2, err := client.Get(idpLoc)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusFound {
		t.Fatalf("IdP authorize status = %d, want 302", resp2.StatusCode)
	}
	cbLoc := resp2.Header.Get("Location")

	req3, _ := http.NewRequest("GET", cbLoc, nil)
	for _, c := range txCookies {
		req3.AddCookie(c)
	}
	resp3, err := client.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	return resp3, resp3.Cookies()
}

func TestSSOHappyPathConfidentialAndPublicPKCE(t *testing.T) {
	for _, tc := range []struct {
		name          string
		secret        string
		requireSecret bool
	}{
		{name: "confidential", secret: "top-secret", requireSecret: true},
		{name: "public_pkce", secret: "", requireSecret: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idp := newMockOIDCIdP(t, "ym-client", tc.secret, tc.requireSecret)
			_, ts, _, _ := newSSOTestServer(t, &config.SSOConfig{
				Enabled:      true,
				ProviderName: "Pocket ID",
				IssuerURL:    idp.server.URL,
				ClientID:     "ym-client",
				ClientSecret: tc.secret,
			}, false)

			resp, cookies := performSSOFlow(t, ts.URL, "/#/usage")
			if resp.StatusCode != http.StatusFound {
				t.Fatalf("callback status = %d, want 302", resp.StatusCode)
			}
			if got := resp.Header.Get("Location"); got != "/#/usage" {
				t.Fatalf("callback redirect = %q, want /#/usage", got)
			}

			var adminCookie *http.Cookie
			for _, c := range cookies {
				if c.Name == "ar_admin" && c.Value != "" {
					adminCookie = c
				}
			}
			if adminCookie == nil {
				t.Fatal("expected ar_admin cookie")
			}

			req, _ := http.NewRequest("GET", ts.URL+"/admin/auth/status", nil)
			req.AddCookie(adminCookie)
			stResp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer stResp.Body.Close()
			var status struct {
				Authenticated   bool              `json:"authenticated"`
				AuthType        string            `json:"auth_type"`
				SSOEnabled      bool              `json:"sso_enabled"`
				SSOProviderName string            `json:"sso_provider_name"`
				User            map[string]string `json:"user"`
			}
			if err := json.NewDecoder(stResp.Body).Decode(&status); err != nil {
				t.Fatal(err)
			}
			if !status.Authenticated || status.AuthType != "oidc" || !status.SSOEnabled || status.SSOProviderName != "Pocket ID" {
				t.Fatalf("unexpected auth status: %+v", status)
			}
			if status.User["email"] != "alice@example.com" || status.User["name"] != "Alice Admin" {
				t.Fatalf("unexpected user metadata: %+v", status.User)
			}

			// Protected admin endpoint works with the cookie.
			reqSum, _ := http.NewRequest("GET", ts.URL+"/admin/api/summary?hours=1", nil)
			reqSum.AddCookie(adminCookie)
			sumResp, err := http.DefaultClient.Do(reqSum)
			if err != nil {
				t.Fatal(err)
			}
			sumResp.Body.Close()
			if sumResp.StatusCode != 200 {
				t.Fatalf("admin summary status = %d, want 200", sumResp.StatusCode)
			}
		})
	}
}

func TestSSOCSRFReplayNonceAndOpenRedirect(t *testing.T) {
	idp := newMockOIDCIdP(t, "ym-client", "sec", true)
	_, ts, _, _ := newSSOTestServer(t, &config.SSOConfig{
		Enabled:      true,
		IssuerURL:    idp.server.URL,
		ClientID:     "ym-client",
		ClientSecret: "sec",
	}, false)
	client := noRedirectClient()

	// 1. Open redirect sanitization (external, protocol-relative, tab, CRLF, backslash, auth path).
	for _, evil := range []string{
		"https://evil.example/steal",
		"//evil.example/steal",
		"/\t/evil.example/steal",
		"/\r\n/evil.example/steal",
		"/\\evil.example/steal",
		"/admin/auth/login?next=/foo",
	} {
		resp, _ := performSSOFlow(t, ts.URL, evil)
		if got := resp.Header.Get("Location"); got != "/" {
			t.Fatalf("next=%q redirected to %q, want /", evil, got)
		}
	}

	// 2. Missing ar_oidc_tx cookie -> invalid_state.
	r1, _ := client.Get(ts.URL + "/admin/auth/login")
	r1.Body.Close()
	txCookies := r1.Cookies()
	r2, _ := client.Get(r1.Header.Get("Location"))
	r2.Body.Close()
	cbURL := r2.Header.Get("Location")

	rMissingCookie, _ := client.Get(cbURL)
	rMissingCookie.Body.Close()
	if got := rMissingCookie.Header.Get("Location"); got != "/?auth_error=invalid_state" {
		t.Fatalf("missing tx cookie redirect = %q, want /?auth_error=invalid_state", got)
	}

	// 3. Wrong state -> invalid_state (and consumes flow).
	badCB, _ := url.Parse(cbURL)
	q := badCB.Query()
	q.Set("state", "tampered")
	badCB.RawQuery = q.Encode()
	reqBadState, _ := http.NewRequest("GET", badCB.String(), nil)
	for _, c := range txCookies {
		reqBadState.AddCookie(c)
	}
	rBadState, _ := client.Do(reqBadState)
	rBadState.Body.Close()
	if got := rBadState.Header.Get("Location"); got != "/?auth_error=invalid_state" {
		t.Fatalf("bad state redirect = %q, want /?auth_error=invalid_state", got)
	}

	// 4. Replay of original callback with original cookie now fails because flow was consumed.
	reqReplay, _ := http.NewRequest("GET", cbURL, nil)
	for _, c := range txCookies {
		reqReplay.AddCookie(c)
	}
	rReplay, _ := client.Do(reqReplay)
	rReplay.Body.Close()
	if got := rReplay.Header.Get("Location"); got != "/?auth_error=invalid_state" {
		t.Fatalf("replay redirect = %q, want /?auth_error=invalid_state", got)
	}

	// 5. Nonce mismatch in ID token is rejected.
	idp.forceBadNonce = true
	rNonce, _ := performSSOFlow(t, ts.URL, "/")
	if got := rNonce.Header.Get("Location"); got != "/?auth_error=invalid_state" {
		t.Fatalf("bad nonce redirect = %q, want /?auth_error=invalid_state", got)
	}
}

func TestSSOAllowlistsAndUserInfoFallback(t *testing.T) {
	idp := newMockOIDCIdP(t, "ym-client", "sec", true)
	srv, ts, _, _ := newSSOTestServer(t, &config.SSOConfig{
		Enabled:       true,
		IssuerURL:     idp.server.URL,
		ClientID:      "ym-client",
		ClientSecret:  "sec",
		AllowedEmails: []string{"Admin@Example.com"},
		AllowedGroups: []string{"yardmaster-admins"},
	}, false)

	// Case-insensitive email match passes.
	idp.nextIDTokenClaims = map[string]any{
		"sub": "u1", "email": "admin@example.com", "email_verified": true,
	}
	resp, _ := performSSOFlow(t, ts.URL, "/#/settings")
	if got := resp.Header.Get("Location"); got != "/#/settings" {
		t.Fatalf("case-insensitive email allowlist failed: %q", got)
	}

	// Unverified email is rejected even if email matches (and no allowed group matches).
	idp.nextIDTokenClaims = map[string]any{
		"sub": "u1", "email": "admin@example.com", "email_verified": false,
	}
	respUnv, _ := performSSOFlow(t, ts.URL, "/")
	if got := respUnv.Header.Get("Location"); got != "/?auth_error=unauthorized" {
		t.Fatalf("unverified email redirect = %q, want /?auth_error=unauthorized", got)
	}

	// Non-matching email, but allowed group via UserInfo fallback succeeds (OR semantics).
	idp.nextIDTokenClaims = map[string]any{
		"sub": "u2",
	}
	idp.nextUserInfoClaims = map[string]any{
		"sub":            "u2",
		"email":          "other@example.com",
		"email_verified": true,
		"groups":         []string{"users", "yardmaster-admins"},
	}
	respUI, _ := performSSOFlow(t, ts.URL, "/#/live")
	if got := respUI.Header.Get("Location"); got != "/#/live" {
		t.Fatalf("userinfo group allowlist redirect = %q, want /#/live", got)
	}

	// Non-matching email AND non-matching group fails.
	idp.nextUserInfoClaims = map[string]any{
		"sub": "u2", "email": "other@example.com", "email_verified": true, "groups": []string{"users"},
	}
	respDeny, _ := performSSOFlow(t, ts.URL, "/")
	if got := respDeny.Header.Get("Location"); got != "/?auth_error=unauthorized" {
		t.Fatalf("unauthorized user redirect = %q, want /?auth_error=unauthorized", got)
	}

	// Custom groups_claim works too.
	srv.ConfigureSSO(&config.SSOConfig{
		Enabled:       true,
		IssuerURL:     idp.server.URL,
		ClientID:      "ym-client",
		ClientSecret:  "sec",
		AllowedGroups: []string{"ops"},
		GroupsClaim:   "roles",
	})
	idp.nextUserInfoClaims = nil
	idp.nextIDTokenClaims = map[string]any{
		"sub": "u3", "email": "ops@example.com", "email_verified": true, "roles": []string{"ops"},
	}
	respCustomClaim, _ := performSSOFlow(t, ts.URL, "/")
	if got := respCustomClaim.Header.Get("Location"); got != "/" {
		t.Fatalf("custom groups claim failed: %q", got)
	}
}

func TestSSOSessionSurvivesRestartAndLogout(t *testing.T) {
	idp := newMockOIDCIdP(t, "ym-client", "sec", true)
	dbPath := filepath.Join(t.TempDir(), "persist.db")

	st1, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Listen:        ":0",
		AdminPassword: "secretpw",
		SSO: &config.SSOConfig{
			Enabled:      true,
			IssuerURL:    idp.server.URL,
			ClientID:     "ym-client",
			ClientSecret: "sec",
			LogoutURL:    idp.server.URL + "/logout",
		},
	}
	cfg.Defaults()
	srv1 := New(proxy.NewProxy(provider.New(cfg), st1, cfg.CostFor), nil, st1, "", "secretpw", "test")
	ts1 := httptest.NewServer(srv1.Handler())

	resp, cookies := performSSOFlow(t, ts1.URL, "/")
	if resp.StatusCode != 302 {
		t.Fatalf("login status = %d", resp.StatusCode)
	}
	var adminCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == "ar_admin" {
			adminCookie = c
		}
	}
	if adminCookie == nil {
		t.Fatal("missing ar_admin cookie")
	}
	ts1.Close()
	st1.Close()

	// Simulated restart: fresh Server with empty in-memory session cache, same SQLite DB.
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	srv2 := New(proxy.NewProxy(provider.New(cfg), st2, cfg.CostFor), nil, st2, "", "secretpw", "test")
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()

	req, _ := http.NewRequest("GET", ts2.URL+"/admin/api/summary?hours=1", nil)
	req.AddCookie(adminCookie)
	rAfterRestart, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rAfterRestart.Body.Close()
	if rAfterRestart.StatusCode != 200 {
		t.Fatalf("session after restart = %d, want 200", rAfterRestart.StatusCode)
	}

	// Logout clears memory + SQLite and returns configured logout_url.
	reqLogout, _ := http.NewRequest("POST", ts2.URL+"/admin/api/logout", nil)
	reqLogout.AddCookie(adminCookie)
	reqLogout.Header.Set("Origin", ts2.URL)
	rLogout, err := http.DefaultClient.Do(reqLogout)
	if err != nil {
		t.Fatal(err)
	}
	defer rLogout.Body.Close()
	var logoutOut map[string]any
	if err := json.NewDecoder(rLogout.Body).Decode(&logoutOut); err != nil {
		t.Fatal(err)
	}
	if logoutOut["ok"] != true || logoutOut["logout_url"] != idp.server.URL+"/logout" {
		t.Fatalf("unexpected logout payload: %+v", logoutOut)
	}

	reqAfterLogout, _ := http.NewRequest("GET", ts2.URL+"/admin/api/summary?hours=1", nil)
	reqAfterLogout.AddCookie(adminCookie)
	rDenied, err := http.DefaultClient.Do(reqAfterLogout)
	if err != nil {
		t.Fatal(err)
	}
	rDenied.Body.Close()
	if rDenied.StatusCode != 401 {
		t.Fatalf("after logout summary = %d, want 401", rDenied.StatusCode)
	}
}

func TestSSODisablePasswordLoginAndSettingsAPI(t *testing.T) {
	idp := newMockOIDCIdP(t, "ym-client", "initial-secret", true)
	_, ts, _, cfgPath := newSSOTestServer(t, &config.SSOConfig{
		Enabled:      true,
		ProviderName: "Pocket ID",
		IssuerURL:    idp.server.URL,
		ClientID:     "ym-client",
		ClientSecret: "initial-secret",
	}, true)

	// 1. Test discovery endpoint.
	reqTest, _ := http.NewRequest("POST", ts.URL+"/admin/api/sso/test",
		strings.NewReader(`{"issuer_url":"`+idp.server.URL+`"}`))
	reqTest.SetBasicAuth("", "secretpw")
	respTest, err := http.DefaultClient.Do(reqTest)
	if err != nil {
		t.Fatal(err)
	}
	defer respTest.Body.Close()
	if respTest.StatusCode != 200 {
		t.Fatalf("sso/test status = %d, want 200", respTest.StatusCode)
	}

	// 2. GET /admin/api/config must redact client_secret.
	reqCfg, _ := http.NewRequest("GET", ts.URL+"/admin/api/config", nil)
	reqCfg.SetBasicAuth("", "secretpw")
	respCfg, err := http.DefaultClient.Do(reqCfg)
	if err != nil {
		t.Fatal(err)
	}
	rawCfgBytes := make([]byte, 0)
	buf := make([]byte, 4096)
	for {
		n, err := respCfg.Body.Read(buf)
		if n > 0 {
			rawCfgBytes = append(rawCfgBytes, buf[:n]...)
		}
		if err != nil {
			break
		}
	}
	respCfg.Body.Close()
	if strings.Contains(string(rawCfgBytes), "initial-secret") {
		t.Fatalf("GET /admin/api/config leaked client_secret: %s", rawCfgBytes)
	}

	// 3. PUT /admin/api/sso rejects disable_password_login when issuer discovery fails.
	badPut, _ := http.NewRequest("PUT", ts.URL+"/admin/api/sso", strings.NewReader(`{
		"enabled": true,
		"issuer_url": "http://127.0.0.1:1",
		"client_id": "ym-client",
		"disable_password_login": true
	}`))
	badPut.SetBasicAuth("", "secretpw")
	respBadPut, err := http.DefaultClient.Do(badPut)
	if err != nil {
		t.Fatal(err)
	}
	respBadPut.Body.Close()
	if respBadPut.StatusCode != 400 {
		t.Fatalf("disable_password_login on bad issuer = %d, want 400", respBadPut.StatusCode)
	}

	// 4. PUT /admin/api/sso without client_secret preserves existing secret on disk.
	okPut, _ := http.NewRequest("PUT", ts.URL+"/admin/api/sso", strings.NewReader(`{
		"enabled": true,
		"provider_name": "Pocket ID",
		"issuer_url": "`+idp.server.URL+`",
		"client_id": "ym-client",
		"disable_password_login": true,
		"auto_redirect": true
	}`))
	okPut.SetBasicAuth("", "secretpw")
	respOKPut, err := http.DefaultClient.Do(okPut)
	if err != nil {
		t.Fatal(err)
	}
	respOKPut.Body.Close()
	if respOKPut.StatusCode != 200 {
		t.Fatalf("PUT /admin/api/sso status = %d, want 200", respOKPut.StatusCode)
	}

	savedBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(savedBytes), "initial-secret") {
		t.Fatalf("PUT /admin/api/sso clobbered saved client_secret:\n%s", savedBytes)
	}

	// 5. Password login and Basic Auth are now blocked, while SSO still works.
	rPw, err := http.Post(ts.URL+"/admin/api/login", "application/json", strings.NewReader(`{"password":"secretpw"}`))
	if err != nil {
		t.Fatal(err)
	}
	rPw.Body.Close()
	if rPw.StatusCode != 403 {
		t.Fatalf("POST /admin/api/login when disabled = %d, want 403", rPw.StatusCode)
	}

	reqBasic, _ := http.NewRequest("GET", ts.URL+"/admin/api/summary?hours=1", nil)
	reqBasic.SetBasicAuth("", "secretpw")
	rBasic, err := http.DefaultClient.Do(reqBasic)
	if err != nil {
		t.Fatal(err)
	}
	rBasic.Body.Close()
	if rBasic.StatusCode != 401 {
		t.Fatalf("BasicAuth when password disabled = %d, want 401", rBasic.StatusCode)
	}

	// SSO still succeeds and authenticates admin API.
	rSSO, cookies := performSSOFlow(t, ts.URL, "/")
	if rSSO.StatusCode != 302 || rSSO.Header.Get("Location") != "/" {
		t.Fatalf("SSO login when password disabled failed: %d -> %q", rSSO.StatusCode, rSSO.Header.Get("Location"))
	}
	var adminCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == "ar_admin" {
			adminCookie = c
		}
	}
	if adminCookie == nil {
		t.Fatal("missing ar_admin cookie")
	}

	// Clear secret via clear_client_secret: true using the SSO cookie.
	clearPut, _ := http.NewRequest("PUT", ts.URL+"/admin/api/sso", strings.NewReader(`{
		"enabled": true,
		"provider_name": "Pocket ID",
		"issuer_url": "`+idp.server.URL+`",
		"client_id": "ym-client",
		"clear_client_secret": true
	}`))
	clearPut.AddCookie(adminCookie)
	clearPut.Header.Set("Origin", ts.URL)
	rClear, err := http.DefaultClient.Do(clearPut)
	if err != nil {
		t.Fatal(err)
	}
	rClear.Body.Close()
	if rClear.StatusCode != 200 {
		t.Fatalf("clear_client_secret status = %d, want 200", rClear.StatusCode)
	}
	savedAfterClear, _ := os.ReadFile(cfgPath)
	if strings.Contains(string(savedAfterClear), "initial-secret") {
		t.Fatalf("clear_client_secret did not clear secret from disk")
	}
}

func TestSSOEmailVerifiedFailClosedAndUserInfoSubMismatch(t *testing.T) {
	idp := newMockOIDCIdP(t, "ym-client", "sec", true)
	_, ts, _, _ := newSSOTestServer(t, &config.SSOConfig{
		Enabled:       true,
		IssuerURL:     idp.server.URL,
		ClientID:      "ym-client",
		ClientSecret:  "sec",
		AllowedEmails: []string{"alice@example.com"},
	}, false)

	// 1. Omitted in ID token + false in UserInfo -> denied.
	idp.nextIDTokenClaims = map[string]any{"sub": "u1", "email": "alice@example.com"}
	idp.nextUserInfoClaims = map[string]any{"sub": "u1", "email": "alice@example.com", "email_verified": false}
	if r, _ := performSSOFlow(t, ts.URL, "/"); r.Header.Get("Location") != "/?auth_error=unauthorized" {
		t.Fatalf("omitted+userinfo false allowed: %q", r.Header.Get("Location"))
	}

	// 2. Omitted everywhere -> denied (fail-closed).
	idp.nextUserInfoClaims = map[string]any{"sub": "u1", "email": "alice@example.com"}
	if r, _ := performSSOFlow(t, ts.URL, "/"); r.Header.Get("Location") != "/?auth_error=unauthorized" {
		t.Fatalf("omitted everywhere allowed: %q", r.Header.Get("Location"))
	}

	// 3. String "false" -> denied.
	idp.nextIDTokenClaims = map[string]any{"sub": "u1", "email": "alice@example.com", "email_verified": "false"}
	idp.nextUserInfoClaims = nil
	if r, _ := performSSOFlow(t, ts.URL, "/"); r.Header.Get("Location") != "/?auth_error=unauthorized" {
		t.Fatalf("string false allowed: %q", r.Header.Get("Location"))
	}

	// 4. Mismatched email between ID token and UserInfo -> denied.
	idp.nextIDTokenClaims = map[string]any{"sub": "u1", "email": "alice@example.com"}
	idp.nextUserInfoClaims = map[string]any{"sub": "u1", "email": "other@example.com", "email_verified": true}
	if r, _ := performSSOFlow(t, ts.URL, "/"); r.Header.Get("Location") != "/?auth_error=unauthorized" {
		t.Fatalf("mismatched email allowed: %q", r.Header.Get("Location"))
	}

	// 5. UserInfo sub mismatch is ignored, so email_verified from mismatched sub cannot grant access.
	idp.nextIDTokenClaims = map[string]any{"sub": "u1", "email": "alice@example.com"}
	idp.nextUserInfoClaims = map[string]any{"sub": "u-different", "email": "alice@example.com", "email_verified": true}
	if r, _ := performSSOFlow(t, ts.URL, "/"); r.Header.Get("Location") != "/?auth_error=unauthorized" {
		t.Fatalf("userinfo sub mismatch allowed: %q", r.Header.Get("Location"))
	}
}

func TestSSOProxyHeadersSecureCookieAndEnvSecret(t *testing.T) {
	t.Setenv("YARDMASTER_SSO_CLIENT_SECRET", "env-sec")
	idp := newMockOIDCIdP(t, "ym-client", "env-sec", true)

	// 1. trust_proxy=false ignores X-Forwarded-Host / X-Forwarded-Proto.
	srv, ts, _, _ := newSSOTestServer(t, &config.SSOConfig{
		Enabled:     true,
		IssuerURL:   idp.server.URL,
		ClientID:    "ym-client",
		RedirectURL: tsPlaceholder(),
	}, false)
	// Replace with no RedirectURL and TrustProxy=false.
	srv.ConfigureSSO(&config.SSOConfig{
		Enabled:   true,
		IssuerURL: idp.server.URL,
		ClientID:  "ym-client",
	})
	req, _ := http.NewRequest("GET", ts.URL+"/admin/auth/login", nil)
	req.Header.Set("X-Forwarded-Host", "evil.example.com")
	req.Header.Set("X-Forwarded-Proto", "https")
	r1, err := noRedirectClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r1.Body.Close()
	authLoc, _ := url.Parse(r1.Header.Get("Location"))
	if strings.Contains(authLoc.Query().Get("redirect_uri"), "evil.example.com") {
		t.Fatalf("untrusted X-Forwarded-Host used in redirect_uri: %s", authLoc.Query().Get("redirect_uri"))
	}

	// 2. trust_proxy=true accepts valid forwarded host, rejects invalid host, and sets Secure only when request is HTTPS.
	srv.ConfigureSSO(&config.SSOConfig{
		Enabled:    true,
		IssuerURL:  idp.server.URL,
		ClientID:   "ym-client",
		TrustProxy: true,
	})
	reqValid, _ := http.NewRequest("GET", ts.URL+"/admin/auth/login", nil)
	reqValid.Header.Set("X-Forwarded-Host", "ym.example.com")
	reqValid.Header.Set("X-Forwarded-Proto", "https")
	r2, _ := noRedirectClient().Do(reqValid)
	r2.Body.Close()
	authLoc2, _ := url.Parse(r2.Header.Get("Location"))
	if got := authLoc2.Query().Get("redirect_uri"); got != "https://ym.example.com/admin/auth/callback" {
		t.Fatalf("trusted proxy redirect_uri = %q", got)
	}

	reqBadHost, _ := http.NewRequest("GET", ts.URL+"/admin/auth/login", nil)
	reqBadHost.Header.Set("X-Forwarded-Host", "evil.com/path@user")
	rBad, _ := noRedirectClient().Do(reqBadHost)
	rBad.Body.Close()
	if got := rBad.Header.Get("Location"); got != "/?auth_error=oidc_error" {
		t.Fatalf("invalid X-Forwarded-Host redirect = %q, want /?auth_error=oidc_error", got)
	}

	// 3. Plain-HTTP password login must NOT set Secure=true on ar_admin even if sso.redirect_url is https://.
	srv.ConfigureSSO(&config.SSOConfig{
		Enabled:     true,
		IssuerURL:   idp.server.URL,
		ClientID:    "ym-client",
		RedirectURL: "https://ym.example.com/admin/auth/callback",
	})
	rPw, err := http.Post(ts.URL+"/admin/api/login", "application/json", strings.NewReader(`{"password":"secretpw"}`))
	if err != nil {
		t.Fatal(err)
	}
	rPw.Body.Close()
	for _, c := range rPw.Cookies() {
		if c.Name == "ar_admin" && c.Secure {
			t.Fatal("ar_admin cookie marked Secure on plain HTTP password login")
		}
	}

	// 4. Env secret flow works end-to-end.
	srv.ConfigureSSO(&config.SSOConfig{
		Enabled:   true,
		IssuerURL: idp.server.URL,
		ClientID:  "ym-client",
	})
	rEnv, _ := performSSOFlow(t, ts.URL, "/")
	if rEnv.StatusCode != 302 || rEnv.Header.Get("Location") != "/" {
		t.Fatalf("env secret SSO login failed: %d -> %q", rEnv.StatusCode, rEnv.Header.Get("Location"))
	}
}

func tsPlaceholder() string { return "" }

func TestSSOBreakGlassReloadAndSessionRevocation(t *testing.T) {
	idp := newMockOIDCIdP(t, "ym-client", "sec", true)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	cfgPath := filepath.Join(dir, "config.yaml")

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	// Start SSO-only with disable_password_login: true and NO admin_password.
	initial := &config.Config{
		Listen: ":0",
		DBPath: dbPath,
		SSO: &config.SSOConfig{
			Enabled:              true,
			IssuerURL:            idp.server.URL,
			ClientID:             "ym-client",
			ClientSecret:         "sec",
			DisablePasswordLogin: true,
		},
	}
	initial.Defaults()
	if err := initial.Validate(); err != nil {
		t.Fatal(err)
	}
	if initial.AdminPassword != "" {
		t.Fatalf("expected empty AdminPassword, got %q", initial.AdminPassword)
	}
	if err := initial.Save(cfgPath); err != nil {
		t.Fatal(err)
	}
	srv := New(proxy.NewProxy(provider.New(initial), st, initial.CostFor), auth.NewKeyStore(nil), st, cfgPath, initial.AdminPassword, "test")
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Sign in via SSO; verify PUT /admin/api/sso refuses disabling disable_password_login while admin_password is empty.
	_, cookies := performSSOFlow(t, ts.URL, "/")
	var ssoCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == "ar_admin" {
			ssoCookie = c
		}
	}
	reqReenable, _ := http.NewRequest("PUT", ts.URL+"/admin/api/sso", strings.NewReader(`{
		"enabled": true,
		"issuer_url": "`+idp.server.URL+`",
		"client_id": "ym-client",
		"disable_password_login": false
	}`))
	reqReenable.AddCookie(ssoCookie)
	reqReenable.Header.Set("Origin", ts.URL)
	rRefused, _ := http.DefaultClient.Do(reqReenable)
	rRefused.Body.Close()
	if rRefused.StatusCode != 400 {
		t.Fatalf("re-enabling password login with empty admin_password = %d, want 400", rRefused.StatusCode)
	}

	// Break-glass recovery: operator edits config.yaml to disable_password_login: false and sets admin_password, then Reload().
	recovered := &config.Config{
		Listen:        ":0",
		DBPath:        dbPath,
		AdminPassword: "recovered-pw",
		SSO: &config.SSOConfig{
			Enabled:              true,
			IssuerURL:            idp.server.URL,
			ClientID:             "ym-client",
			ClientSecret:         "sec",
			DisablePasswordLogin: false,
		},
	}
	if err := recovered.Save(cfgPath); err != nil {
		t.Fatal(err)
	}
	srv.Reload()

	// New password works immediately without restart, and "admin" was never written.
	rLogin, err := http.Post(ts.URL+"/admin/api/login", "application/json", strings.NewReader(`{"password":"recovered-pw"}`))
	if err != nil {
		t.Fatal(err)
	}
	rLogin.Body.Close()
	if rLogin.StatusCode != 200 {
		t.Fatalf("recovered password login = %d, want 200", rLogin.StatusCode)
	}
	var pwCookie *http.Cookie
	for _, c := range rLogin.Cookies() {
		if c.Name == "ar_admin" {
			pwCookie = c
		}
	}

	// Same-site CSRF guard rejects Sec-Fetch-Site: cross-site / same-site or mismatched Origin on cookie-authed POST.
	reqCSRF, _ := http.NewRequest("POST", ts.URL+"/admin/api/reload", nil)
	reqCSRF.AddCookie(pwCookie)
	reqCSRF.Header.Set("Sec-Fetch-Site", "same-site")
	rCSRF, _ := http.DefaultClient.Do(reqCSRF)
	rCSRF.Body.Close()
	if rCSRF.StatusCode != 403 {
		t.Fatalf("same-site CSRF status = %d, want 403", rCSRF.StatusCode)
	}

	reqOrigin, _ := http.NewRequest("POST", ts.URL+"/admin/api/reload", nil)
	reqOrigin.AddCookie(pwCookie)
	reqOrigin.Header.Set("Origin", "https://attacker.example")
	rOrigin, _ := http.DefaultClient.Do(reqOrigin)
	rOrigin.Body.Close()
	if rOrigin.StatusCode != 403 {
		t.Fatalf("mismatched Origin CSRF status = %d, want 403", rOrigin.StatusCode)
	}

	// Disabling SSO revokes active OIDC sessions immediately.
	srv.ConfigureSSO(&config.SSOConfig{Enabled: false})
	reqOIDCAfterDisable, _ := http.NewRequest("GET", ts.URL+"/admin/api/summary?hours=1", nil)
	reqOIDCAfterDisable.AddCookie(ssoCookie)
	rOIDCDisabled, _ := http.DefaultClient.Do(reqOIDCAfterDisable)
	rOIDCDisabled.Body.Close()
	if rOIDCDisabled.StatusCode != 401 {
		t.Fatalf("OIDC session after sso.enabled=false = %d, want 401", rOIDCDisabled.StatusCode)
	}

	// Disabled SSO returns 404 on /admin/auth/login and /admin/auth/callback.
	r404, _ := http.Get(ts.URL + "/admin/auth/login")
	r404.Body.Close()
	if r404.StatusCode != 404 {
		t.Fatalf("disabled SSO login status = %d, want 404", r404.StatusCode)
	}
}

func TestSSOAuthorizeErrors(t *testing.T) {
	idp := newMockOIDCIdP(t, "ym-client", "sec", true)
	_, ts, _, _ := newSSOTestServer(t, &config.SSOConfig{
		Enabled:      true,
		IssuerURL:    idp.server.URL,
		ClientID:     "ym-client",
		ClientSecret: "sec",
	}, false)

	idp.forceAuthorizeError = "access_denied"
	if r, _ := performSSOFlow(t, ts.URL, "/"); r.Header.Get("Location") != "/?auth_error=access_denied" {
		t.Fatalf("access_denied redirect = %q", r.Header.Get("Location"))
	}
	idp.forceAuthorizeError = "invalid_request"
	if r, _ := performSSOFlow(t, ts.URL, "/"); r.Header.Get("Location") != "/?auth_error=invalid_request" {
		t.Fatalf("invalid_request redirect = %q", r.Header.Get("Location"))
	}
	idp.forceAuthorizeError = "server_error"
	if r, _ := performSSOFlow(t, ts.URL, "/"); r.Header.Get("Location") != "/?auth_error=oidc_error" {
		t.Fatalf("server_error redirect = %q", r.Header.Get("Location"))
	}
}

