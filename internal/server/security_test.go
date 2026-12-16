package server

import (
	"io"
	"net/http"
	"net/http/httptest"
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

func newSecurityTestServer(t *testing.T, adminPass string) (*Server, *httptest.Server) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Config{
		Listen:        "127.0.0.1:0",
		AdminPassword: adminPass,
		Keys:          []*config.Key{{Key: "ar-test", Name: "test", Allow: []string{"*"}}},
	}
	cfg.Defaults()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	reg := provider.New(cfg)
	p := proxy.NewProxy(reg, st, cfg.CostFor)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatal(err)
	}
	srv := New(p, auth.NewKeyStore(cfg.Keys), st, cfgPath, adminPass, "test")
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

func TestBasicAuthRateLimitAndLockout(t *testing.T) {
	_, ts := newSecurityTestServer(t, "correct-password")

	for i := 0; i < loginMaxFails; i++ {
		req, _ := http.NewRequest("GET", ts.URL+"/admin/api/version", nil)
		req.SetBasicAuth("", "wrong-password")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Fatalf("attempt %d: status = %d, want 401", i+1, resp.StatusCode)
		}
	}

	// Even with the right password, the 6th attempt from the banned IP must be 429.
	req, _ := http.NewRequest("GET", ts.URL+"/admin/api/version", nil)
	req.SetBasicAuth("", "correct-password")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("locked out status = %d, want 429", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("missing Retry-After header on 429")
	}
}

func TestPBKDF2PasswordLoginAndBasicAuth(t *testing.T) {
	hash, err := config.HashPassword("hashed-secret-pw")
	if err != nil {
		t.Fatal(err)
	}
	_, ts := newSecurityTestServer(t, hash)

	// Basic auth with PBKDF2 hash works
	req, _ := http.NewRequest("GET", ts.URL+"/admin/api/version", nil)
	req.SetBasicAuth("", "hashed-secret-pw")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("BasicAuth with PBKDF2 hash = %d, want 200", resp.StatusCode)
	}

	// Cookie login with PBKDF2 hash works
	loginReq, _ := http.NewRequest("POST", ts.URL+"/admin/api/login", strings.NewReader(`{"password":"hashed-secret-pw"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginResp, err := http.DefaultClient.Do(loginReq)
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != 200 {
		t.Fatalf("cookie login with PBKDF2 hash = %d, want 200", loginResp.StatusCode)
	}
}

func TestCSRFGuardAndSecurityHeaders(t *testing.T) {
	_, ts := newSecurityTestServer(t, "secret-pw")

	loginReq, _ := http.NewRequest("POST", ts.URL+"/admin/api/login", strings.NewReader(`{"password":"secret-pw"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginResp, err := http.DefaultClient.Do(loginReq)
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	var cookie *http.Cookie
	for _, c := range loginResp.Cookies() {
		if c.Name == "ar_admin" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("missing ar_admin cookie")
	}

	// 1. Cookie-authed POST with no Origin, Referer, Sec-Fetch-Site, or X-Yardmaster-CSRF -> 403
	r1, _ := http.NewRequest("POST", ts.URL+"/admin/api/reload", nil)
	r1.AddCookie(cookie)
	resp1, err := http.DefaultClient.Do(r1)
	if err != nil {
		t.Fatal(err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != 403 {
		t.Fatalf("missing origin/csrf header = %d, want 403", resp1.StatusCode)
	}

	// 2. Cookie-authed POST with mismatched Referer -> 403
	r2, _ := http.NewRequest("POST", ts.URL+"/admin/api/reload", nil)
	r2.AddCookie(cookie)
	r2.Header.Set("Referer", "https://evil.example/csrf.html")
	resp2, err := http.DefaultClient.Do(r2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != 403 {
		t.Fatalf("mismatched Referer = %d, want 403", resp2.StatusCode)
	}

	// 3. Cookie-authed POST with X-Yardmaster-CSRF: 1 -> 200
	r3, _ := http.NewRequest("POST", ts.URL+"/admin/api/reload", nil)
	r3.AddCookie(cookie)
	r3.Header.Set("X-Yardmaster-CSRF", "1")
	resp3, err := http.DefaultClient.Do(r3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != 200 {
		t.Fatalf("X-Yardmaster-CSRF = %d, want 200", resp3.StatusCode)
	}

	// 4. Security headers present on dashboard/admin routes
	resp4, err := http.Get(ts.URL + "/admin/auth/status")
	if err != nil {
		t.Fatal(err)
	}
	resp4.Body.Close()
	if got := resp4.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", got)
	}
	if got := resp4.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options = %q", got)
	}
	if got := resp4.Header.Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q", got)
	}
	if got := resp4.Header.Get("Content-Security-Policy"); !strings.Contains(got, "frame-ancestors 'none'") {
		t.Errorf("Content-Security-Policy = %q", got)
	}
}

func TestLiveSSEExitsOnBeginShutdown(t *testing.T) {
	srv, ts := newSecurityTestServer(t, "pw")

	req, _ := http.NewRequest("GET", ts.URL+"/admin/api/live", nil)
	req.SetBasicAuth("", "pw")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("live SSE status = %d", resp.StatusCode)
	}

	done := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(resp.Body)
		done <- err
	}()

	srv.BeginShutdown()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("SSE read failed on shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("live SSE stream did not exit promptly on BeginShutdown")
	}
}
