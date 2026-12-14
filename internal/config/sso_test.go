package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSSOConfigDisabledValidatesWithoutURLs(t *testing.T) {
	c := &Config{
		SSO: &SSOConfig{
			Enabled: false,
		},
	}
	c.Defaults()
	if err := c.Validate(); err != nil {
		t.Fatalf("disabled sso should validate cleanly, got: %v", err)
	}
	if c.AdminPassword != "admin" {
		t.Fatalf("AdminPassword = %q, want admin when SSO disabled", c.AdminPassword)
	}
}

func TestSSOConfigValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		sso  *SSOConfig
		want string
	}{
		{
			name: "disable password without enabled",
			sso:  &SSOConfig{Enabled: false, DisablePasswordLogin: true},
			want: "disable_password_login requires sso.enabled",
		},
		{
			name: "missing issuer",
			sso:  &SSOConfig{Enabled: true, ClientID: "cid"},
			want: "issuer_url is required",
		},
		{
			name: "bad issuer scheme",
			sso:  &SSOConfig{Enabled: true, IssuerURL: "ftp://id.example.com", ClientID: "cid"},
			want: "issuer_url must be a valid http(s) URL",
		},
		{
			name: "missing client_id",
			sso:  &SSOConfig{Enabled: true, IssuerURL: "https://id.example.com"},
			want: "client_id is required",
		},
		{
			name: "bad redirect_url",
			sso:  &SSOConfig{Enabled: true, IssuerURL: "https://id.example.com", ClientID: "cid", RedirectURL: "/relative"},
			want: "redirect_url must be a valid http(s) URL",
		},
		{
			name: "bad logout_url",
			sso:  &SSOConfig{Enabled: true, IssuerURL: "https://id.example.com", ClientID: "cid", LogoutURL: "javascript:alert(1)"},
			want: "logout_url must be a valid http(s) URL",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Config{SSO: tc.sso}
			c.Defaults()
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestSSOConfigDefaultsSkipAdminPasswordWhenSSOEnabled(t *testing.T) {
	for _, disablePW := range []bool{false, true} {
		c := &Config{
			SSO: &SSOConfig{
				Enabled:              true,
				IssuerURL:            "https://id.example.com",
				ClientID:             "yardmaster",
				DisablePasswordLogin: disablePW,
			},
		}
		c.Defaults()
		if err := c.Validate(); err != nil {
			t.Fatalf("validate (disablePW=%v): %v", disablePW, err)
		}
		if c.AdminPassword != "" {
			t.Fatalf("AdminPassword = %q, want empty when SSO is enabled (disablePW=%v)", c.AdminPassword, disablePW)
		}
	}
}

func TestSSOConfigEffectiveHelpersAndJSONRedaction(t *testing.T) {
	t.Setenv("YARDMASTER_SSO_CLIENT_SECRET", "env-secret")

	s := &SSOConfig{
		Enabled:       true,
		IssuerURL:     "  https://id.example.com  ",
		ClientID:      "  ym  ",
		AllowedGroups: []string{"admins"},
	}
	if got := s.EffectiveProviderName(); got != "SSO" {
		t.Fatalf("EffectiveProviderName = %q, want SSO", got)
	}
	if got := s.EffectiveGroupsClaim(); got != "groups" {
		t.Fatalf("EffectiveGroupsClaim = %q, want groups", got)
	}
	sec, fromEnv := s.EffectiveClientSecret()
	if sec != "env-secret" || !fromEnv {
		t.Fatalf("EffectiveClientSecret = (%q, %v), want (env-secret, true)", sec, fromEnv)
	}
	s.ClientSecret = "cfg-secret"
	sec, fromEnv = s.EffectiveClientSecret()
	if sec != "cfg-secret" || fromEnv {
		t.Fatalf("EffectiveClientSecret with cfg = (%q, %v), want (cfg-secret, false)", sec, fromEnv)
	}

	scopes := s.EffectiveScopes()
	wantScopes := []string{"openid", "email", "profile", "groups"}
	if strings.Join(scopes, ",") != strings.Join(wantScopes, ",") {
		t.Fatalf("EffectiveScopes = %v, want %v", scopes, wantScopes)
	}

	// Custom scopes must not implicitly append "groups" (providers like Google/Entra reject unknown scopes).
	s.Scopes = []string{"profile"}
	scopes = s.EffectiveScopes()
	wantCustom := []string{"openid", "profile"}
	if strings.Join(scopes, ",") != strings.Join(wantCustom, ",") {
		t.Fatalf("EffectiveScopes custom = %v, want %v", scopes, wantCustom)
	}

	// Custom groups_claim with default scopes must not append "groups" either.
	s.Scopes = nil
	s.GroupsClaim = "roles"
	scopes = s.EffectiveScopes()
	wantRoles := []string{"openid", "email", "profile"}
	if strings.Join(scopes, ",") != strings.Join(wantRoles, ",") {
		t.Fatalf("EffectiveScopes custom groups_claim = %v, want %v", scopes, wantRoles)
	}

	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "cfg-secret") || strings.Contains(string(b), "client_secret") {
		t.Fatalf("json.Marshal leaked client_secret: %s", b)
	}
}
