// Package config loads and validates the yardmaster YAML config.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen        string           `yaml:"listen"`
	AdminPassword string           `yaml:"admin_password"`
	SSO           *SSOConfig       `yaml:"sso,omitempty"`
	DBPath        string           `yaml:"db_path"`
	RetentionDays int              `yaml:"retention_days" json:"retention_days"` // prune requests older than this; 0 = keep forever
	Routing       Routing          `yaml:"routing"`
	Providers     []*Provider      `yaml:"providers"`
	Routes        []*Route         `yaml:"routes"`
	Combos        []*Combo         `yaml:"combos"`
	Keys          []*Key           `yaml:"keys"`
	Costs         map[string]*Cost `yaml:"costs"` // $ per 1M tokens, overrides defaults
}

// SSOConfig configures OpenID Connect (OIDC) Single Sign-On for the admin
// dashboard (e.g., Pocket ID, Authentik, Keycloak). ClientSecret uses json:"-"
// so it never serializes into admin API responses.
type SSOConfig struct {
	Enabled              bool     `yaml:"enabled" json:"enabled"`
	ProviderName         string   `yaml:"provider_name,omitempty" json:"provider_name,omitempty"`
	IssuerURL            string   `yaml:"issuer_url" json:"issuer_url"`
	ClientID             string   `yaml:"client_id" json:"client_id"`
	ClientSecret         string   `yaml:"client_secret,omitempty" json:"-"`
	RedirectURL          string   `yaml:"redirect_url,omitempty" json:"redirect_url,omitempty"`
	Scopes               []string `yaml:"scopes,omitempty" json:"scopes,omitempty"`
	AllowedEmails        []string `yaml:"allowed_emails,omitempty" json:"allowed_emails,omitempty"`
	AllowedGroups        []string `yaml:"allowed_groups,omitempty" json:"allowed_groups,omitempty"`
	GroupsClaim          string   `yaml:"groups_claim,omitempty" json:"groups_claim,omitempty"`
	DisablePasswordLogin bool     `yaml:"disable_password_login,omitempty" json:"disable_password_login,omitempty"`
	AutoRedirect         bool     `yaml:"auto_redirect,omitempty" json:"auto_redirect,omitempty"`
	TrustProxy           bool     `yaml:"trust_proxy,omitempty" json:"trust_proxy,omitempty"`
	LogoutURL            string   `yaml:"logout_url,omitempty" json:"logout_url,omitempty"`
}

// EffectiveProviderName returns the configured display label or "SSO".
func (s *SSOConfig) EffectiveProviderName() string {
	if s == nil {
		return "SSO"
	}
	if n := strings.TrimSpace(s.ProviderName); n != "" {
		return n
	}
	return "SSO"
}

// EffectiveClientSecret returns the client secret from config or, if unset,
// from YARDMASTER_SSO_CLIENT_SECRET. The boolean reports whether it came from env.
func (s *SSOConfig) EffectiveClientSecret() (string, bool) {
	if s != nil && s.ClientSecret != "" {
		return s.ClientSecret, false
	}
	if env := os.Getenv("YARDMASTER_SSO_CLIENT_SECRET"); env != "" {
		return env, true
	}
	return "", false
}

// EffectiveScopes returns the OIDC scopes to request, defaulting to
// ["openid", "email", "profile"] and ensuring "openid" is included. When using
// default scopes and the default "groups" claim with allowed_groups configured,
// "groups" is appended automatically.
func (s *SSOConfig) EffectiveScopes() []string {
	var out []string
	hasCustomScopes := false
	if s != nil {
		for _, sc := range s.Scopes {
			sc = strings.TrimSpace(sc)
			if sc != "" && !slices.Contains(out, sc) {
				out = append(out, sc)
				hasCustomScopes = true
			}
		}
	}
	if len(out) == 0 {
		out = []string{"openid", "email", "profile"}
	} else if !slices.Contains(out, "openid") {
		out = append([]string{"openid"}, out...)
	}
	if !hasCustomScopes && s != nil && len(s.AllowedGroups) > 0 && s.EffectiveGroupsClaim() == "groups" && !slices.Contains(out, "groups") {
		out = append(out, "groups")
	}
	return out
}

// EffectiveGroupsClaim returns the ID token / UserInfo claim key holding
// user groups, defaulting to "groups".
func (s *SSOConfig) EffectiveGroupsClaim() string {
	if s == nil {
		return "groups"
	}
	if c := strings.TrimSpace(s.GroupsClaim); c != "" {
		return c
	}
	return "groups"
}

// Clone returns a deep copy of SSOConfig (nil-safe).
func (s *SSOConfig) Clone() *SSOConfig {
	if s == nil {
		return nil
	}
	cp := *s
	cp.Scopes = slices.Clone(s.Scopes)
	cp.AllowedEmails = slices.Clone(s.AllowedEmails)
	cp.AllowedGroups = slices.Clone(s.AllowedGroups)
	return &cp
}

// PasswordLoginDisabled reports whether password/Basic-Auth login is disabled
// in favor of SSO.
func (c *Config) PasswordLoginDisabled() bool {
	return c != nil && c.SSO != nil && c.SSO.Enabled && c.SSO.DisablePasswordLogin
}

// Routing holds fleet-wide defaults; empty fields inherit the built-in
// defaults (priority / first). Route.Strategy and Provider.Rotation override
// these per route/provider.
type Routing struct {
	Strategy string    `yaml:"strategy" json:"strategy"`                     // priority | weighted-rr
	Rotation string    `yaml:"rotation" json:"rotation"`                     // first | round_robin
	Affinity *Affinity `yaml:"affinity,omitempty" json:"affinity,omitempty"` // nil = disabled (session affinity off)
}

// Affinity pins a coding-agent session to the provider+connection that served
// its first request (TTL-bound) so upstream prompt caches — paid cache_write
// on every inject_cache_control request — actually hit. Header names the
// inbound session header (default x-session-id; the anthropic
// metadata.user_id and openai user body fields are always consulted too).
type Affinity struct {
	Enabled bool   `yaml:"enabled" json:"enabled"`
	TTLS    int    `yaml:"ttl_s" json:"ttl_s"`   // binding lifetime; 0 = default (3600), negative = invalid
	Header  string `yaml:"header" json:"header"` // inbound session header; "" = x-session-id
}

// DefaultAffinityTTLS is the binding lifetime when ttl_s is 0/unset: an
// hour comfortably covers a coding-agent turn incl. its subagent fan-out.
const DefaultAffinityTTLS = 3600

// DefaultAffinityHeader is the session header consulted when config.Header
// is empty.
const DefaultAffinityHeader = "x-session-id"

// EffectiveTTL returns the binding lifetime in seconds: the configured ttl_s,
// or the default when unset (0). Negative never reaches here (Validate
// rejects it); treated as the default defensively so a bypassing caller
// can't produce a past-expiry binding on every write.
func (a *Affinity) EffectiveTTL() int {
	if a == nil || a.TTLS <= 0 {
		return DefaultAffinityTTLS
	}
	return a.TTLS
}

// EffectiveHeader returns the inbound session header name: the configured
// header, or the built-in default when unset.
func (a *Affinity) EffectiveHeader() string {
	if a == nil || a.Header == "" {
		return DefaultAffinityHeader
	}
	return a.Header
}

type Provider struct {
	Name               string            `yaml:"name"`
	Prefix             string            `yaml:"prefix"` // short routing prefix; models exposed as "prefix/model"
	BaseURL            string            `yaml:"base_url"`
	ProxyURL           string            `yaml:"proxy_url"` // outbound proxy for upstream dispatch (http|https|socks5); "" = direct
	Wire               string            `yaml:"wire"`      // "openai" | "anthropic"
	Session            string            `yaml:"session"`   // "opencode" adds x-opencode-session/client headers
	Preset             string            `yaml:"preset"`    // registry id this provider was created from (e.g. "opencode-go"); "" = custom
	Disabled           bool              `yaml:"disabled"`
	Auth               AuthConf          `yaml:"auth"`
	Models             []string          `yaml:"models"`               // upstream models this provider serves; empty = any
	ModelMap           map[string]string `yaml:"model_map"`            // requested model -> upstream model id
	DispatchIntervalMS int               `yaml:"dispatch_interval_ms"` // per-key min interval between request starts; 0 = unthrottled
	DispatchBurst      int               `yaml:"dispatch_burst"`       // immediate dispatch slots before spacing applies; 0/1 = strict spacing
	ExtraHeaders       map[string]string `yaml:"extra_headers"`
	BodyOverrides      map[string]any    `yaml:"body_overrides"`
	BodyOverridesMode  string            `yaml:"body_overrides_mode"`  // "" = fill (default); override = replace client-sent keys
	AdaptiveThinking   bool              `yaml:"adaptive_thinking"`    // zai-style thinking:{type:adaptive}+output_config.effort
	InjectCacheControl bool              `yaml:"inject_cache_control"` // add ephemeral markers when translating to anthropic wire
	ZcodeSigning       bool              `yaml:"zcode_signing"`        // zai: ZCode desktop parity (identity headers + Client-Signing V4)
	StartPlan          bool              `yaml:"start_plan"`           // zai: start-plan gateway (zcode.z.ai) — Bearer-JWT auth, no client signing
	Subscription       string            `yaml:"subscription"`         // curation guardrail: ""|goat|pro|max — dashboard filters/expose-alls cap to this plan tier
	HeadersTimeoutS    int               `yaml:"headers_timeout_s"`    // max wait for upstream response headers (default 60)
	Rotation           string            `yaml:"rotation"`             // first (default) | round_robin — starting key/account per request
	SkipWhenExhausted  bool              `yaml:"skip_when_exhausted"`  // route around this provider while its billing windows report exhausted
}

type AuthConf struct {
	Type        string       `yaml:"type"` // static | oauth
	Keys        []string     `yaml:"keys"`
	KeyLabels   []string     `yaml:"key_labels"`   // optional, index-aligned with Keys
	KeyDisabled []bool       `yaml:"key_disabled"` // optional, index-aligned with Keys; true = key excluded from dispatch
	OAuth       []*OAuthAcct `yaml:"oauth_accounts"`
}

// KeyLabel returns the display label for key i (default "Key N").
func (a *AuthConf) KeyLabel(i int) string {
	if i < len(a.KeyLabels) && a.KeyLabels[i] != "" {
		return a.KeyLabels[i]
	}
	return fmt.Sprintf("Key %d", i+1)
}

type OAuthAcct struct {
	Name          string `yaml:"name"`
	Kind          string `yaml:"kind"` // claude-code | codex | qwen | copilot | opencode | gemini-cli | custom
	RefreshTok    string `yaml:"refresh_token"`
	AccessTok     string `yaml:"access_token"`
	ExpiresAt     int64  `yaml:"expires_at"`     // unix seconds
	AccountID     string `yaml:"account_id"`     // codex: chatgpt-account-id header
	TokenEndpoint string `yaml:"token_endpoint"` // overrides the kind default
	ClientID      string `yaml:"client_id"`      // overrides the kind default
	Disabled      bool   `yaml:"disabled"`
}

type Route struct {
	Match    string   `yaml:"match" json:"match"`       // exact model id or "prefix*"
	Chain    []string `yaml:"chain" json:"chain"`       // provider names, tried in order
	Strategy string   `yaml:"strategy" json:"strategy"` // priority (default) | weighted-rr
	Weights  []int    `yaml:"weights" json:"weights"`   // weighted-rr only; index-aligned with Chain
}

type Key struct {
	Key   string   `yaml:"key"`
	Name  string   `yaml:"name"`
	Allow []string `yaml:"allow"`           // route/model patterns; ["*"] = all
	RPM   int      `yaml:"rpm"`             // inbound requests-per-minute limit; 0 = unlimited
	Usage *bool    `yaml:"usage,omitempty"` // nil = may read GET /v1/usage (default ON); false = revoked
	// MonthlyUSD caps the key's calendar-month-to-date spend, enforced in the
	// server's auth wrap before dispatch. Spend is queried from the store at
	// gate time — never persisted as key state. 0 = unlimited (default: no
	// behavior change for keys without a budget).
	MonthlyUSD float64 `yaml:"monthly_usd,omitempty"`
	// CreatedAt is when the key was issued (unix ms, same unit as the store's
	// request ts so one formatter renders both). 0 on legacy hand-written keys.
	CreatedAt int64 `yaml:"created_at,omitempty"`
}

// Combo is a named virtual model (exposed as "combo/<name>") pooling model
// ids across several providers. Model is the natural id every member serves;
// omit it and each member dispatches its own (per-member Model required).
// Member order is the failover chain; "all keys, auto" = no key selection.
// A combo is homogeneous: all-chat or all-decision (classifier) members —
// Type pins which ("chat" default, "decision" all-classifier); decision
// combos advertise on /v1/systemone/models, chat combos on /v1/models.
type Combo struct {
	Name     string         `yaml:"name" json:"name"`                     // exposed id is combo/<name>
	Model    string         `yaml:"model" json:"model"`                   // optional natural id; empty = per-member ids
	Type     string         `yaml:"type,omitempty" json:"type,omitempty"` // "" | chat | decision
	Strategy string         `yaml:"strategy" json:"strategy"`             // "" inherit | priority | weighted-rr | adaptive (chat only)
	Members  []*ComboMember `yaml:"members" json:"members"`
}

// ComboMember is one provider in the pool. Keys lists key labels (static) or
// oauth account names to pin; empty = all enabled connections of the provider.
// Model is the upstream id at that provider — required when the combo has no
// model, else defaults to the combo's (set it when the provider curates a
// different id for the same model, e.g. "deepseek/deepseek-v4.1-flash" vs
// "deepseek-v4.1-flash"). Weight drives weighted-rr head selection.
type ComboMember struct {
	Provider string   `yaml:"provider" json:"provider"`
	Model    string   `yaml:"model,omitempty" json:"model,omitempty"`
	Keys     []string `yaml:"keys,omitempty" json:"keys,omitempty"`
	Weight   int      `yaml:"weight,omitempty" json:"weight,omitempty"`
}

// ComboID is the advertised model id for a combo name.
func ComboID(name string) string { return "combo/" + name }

// comboKeyExists reports whether label names one of the provider's usable
// connections: a static key label or an oauth account name.
func comboKeyExists(p *Provider, label string) bool {
	if p == nil {
		return false
	}
	for i := range p.Auth.Keys {
		if p.Auth.KeyLabel(i) == label {
			return true
		}
	}
	for _, a := range p.Auth.OAuth {
		if a.Name == label {
			return true
		}
	}
	return false
}

// mapContains reports whether the model_map curates id.
func mapContains(m map[string]string, id string) bool {
	if m == nil {
		return false
	}
	_, ok := m[id]
	return ok
}

// ValidComboName reports whether s is a usable combo name: a model-id-like
// slug (lowercase alnum, dot, hyphen; no slash — it rides behind "combo/").
func ValidComboName(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

// UsageAllowed reports whether the key may read the usage endpoint.
func (k *Key) UsageAllowed() bool {
	return k == nil || k.Usage == nil || *k.Usage
}

// AuthKindDefaults returns the baked-in OAuth token endpoint + client_id for
// known account kinds. ok=false for kinds without verified public defaults
// (e.g. "opencode") — those must set token_endpoint + client_id in config.
func AuthKindDefaults(kind string) (endpoint, clientID string, ok bool) {
	switch kind {
	case "claude-code":
		return "https://platform.claude.com/v1/oauth/token",
			"9d1c250a-e61b-44d9-88ed-5944d1962f5e", true
	case "codex":
		return "https://auth.openai.com/oauth/token",
			"app_EMoamEEZ73f0CkXaXp7hrann", true
	case "qwen":
		// Qwen Code CLI's OAuth app (qwen-code packages/core/src/qwen/qwenOAuth2.ts)
		return "https://chat.qwen.ai/api/v1/oauth2/token",
			"f0304373b74a44d2b584a3fb70ca9e56", true
	case "gemini-cli":
		// Gemini CLI's Google OAuth app — refresh default ONLY. Serving gemini
		// upstreams needs a static API key today (x-goog-api-key): the Code
		// Assist endpoint these credentials target is a different API shape
		// (v1internal) and out of scope.
		return "https://oauth2.googleapis.com/token",
			"681255809395-oo8ft2oprdrnp9e3aqf6av3hmdib135j", true
	case "copilot":
		// Copilot has no refresh grant: refresh_token carries the long-lived
		// GitHub access token, exchanged for a short-lived Copilot token at
		// dispatch time (proxy). Endpoint/client_id left unset on purpose.
		return "", "", false
	}
	return "", "", false
}

// ValidSubscription reports whether s is an acceptable provider subscription
// plan tier: "" (none) | goat | pro | max | free (Ollama's lowest tier).
func ValidSubscription(s string) bool {
	switch s {
	case "", "goat", "pro", "max", "free":
		return true
	}
	return false
}

// ValidPrefix reports whether s is an acceptable routing prefix.
func ValidPrefix(s string) bool {
	if len(s) == 0 || len(s) > 12 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// Cost is USD per 1M tokens.
type Cost struct {
	Input      float64 `yaml:"input"`
	Output     float64 `yaml:"output"`
	CacheRead  float64 `yaml:"cache_read"`
	CacheWrite float64 `yaml:"cache_write"`
}

// DefaultCosts are rough published-rate estimates ($/Mtok); config `costs` overrides.
// ponytail: coarse estimates on purpose — override per model in config for exact billing.
// DeepSeek entries use published peak prices (off-peak = half; peak 01–04 + 06–10
// UTC Mon–Fri); deepseek-v4-flash/-vision-exp are retired ids still served by
// V4.1-Flash at Flash price.
var DefaultCosts = map[string]*Cost{
	"deepseek":                     {Input: 0.30, Output: 1.20, CacheRead: 0.006},
	"deepseek-flash":               {Input: 0.30, Output: 1.20, CacheRead: 0.006},
	"deepseek-v4-flash":            {Input: 0.30, Output: 1.20, CacheRead: 0.006},
	"deepseek-v4-flash-vision-exp": {Input: 0.30, Output: 1.20, CacheRead: 0.006},
	"deepseek-v4-pro":              {Input: 1.32, Output: 3.96, CacheRead: 0.044},
	// GLM (Z.ai pay-as-you-go rates, Sep 2026). GLM Coding Plan traffic is
	// flat-rate credits — these only drive dashboard estimates. glm-5.2
	// auto-routes to 5.3 upstream at the same rate; flashx is served by
	// CommandCode, not the coding plan.
	"glm-5.3":          {Input: 1.40, Output: 4.40, CacheRead: 0.26},
	"glm-5.3-flash":    {Input: 0.075, Output: 0.25, CacheRead: 0.015},
	"glm-5.3-flashx":   {Input: 0.37, Output: 1.25, CacheRead: 0.075},
	"glm-5.2":          {Input: 1.40, Output: 4.40, CacheRead: 0.26},
	"claude-sonnet-5":  {Input: 3.00, Output: 15.00, CacheRead: 0.30, CacheWrite: 3.75},
	"claude-opus-5":    {Input: 15.00, Output: 75.00, CacheRead: 1.50, CacheWrite: 18.75},
	"claude-haiku-4.5": {Input: 1.00, Output: 5.00, CacheRead: 0.10},
	// OpenAI platform (pay-as-you-go) list prices, fetched from models.dev's
	// "openai" entry 2026-11-20. Without these every gpt-* model priced as $0
	// and the dashboard reported no spend. Subscription providers (Codex,
	// Claude Code) are still forced to 0 by costFor — catalog prices are
	// reference metadata only there.
	"gpt-6.2-sol":   {Input: 2.00, Output: 10.00, CacheRead: 0.10, CacheWrite: 2.50},
	"gpt-6.2-astra": {Input: 8.00, Output: 40.00, CacheRead: 0.40, CacheWrite: 10.00},
	"gpt-6.1-sol":   {Input: 2.00, Output: 10.00, CacheRead: 0.10, CacheWrite: 2.50},
	"gpt-6.1-terra": {Input: 1.00, Output: 5.00, CacheRead: 0.05, CacheWrite: 1.25},
	"gpt-6-sol":     {Input: 2.00, Output: 10.00, CacheRead: 0.20, CacheWrite: 2.50},
	"gpt-6-astra":   {Input: 10.00, Output: 50.00, CacheRead: 1.00, CacheWrite: 12.50},
	"gpt-6-luna":    {Input: 0.10, Output: 0.50, CacheRead: 0.01, CacheWrite: 0.125},
	"gpt-5.6-sol":   {Input: 4.00, Output: 20.00, CacheRead: 0.40, CacheWrite: 5.00},
	"gpt-5.6-terra": {Input: 2.00, Output: 12.00, CacheRead: 0.20, CacheWrite: 2.50},
	"gpt-5.6-luna":  {Input: 0.20, Output: 1.20, CacheRead: 0.02, CacheWrite: 0.25},
	"gpt-5.5":       {Input: 5.00, Output: 30.00, CacheRead: 0.50},
	"gpt-5.4-pro":   {Input: 30.00, Output: 180.00},
	"gpt-5.4":       {Input: 2.50, Output: 15.00, CacheRead: 0.25},
	"gpt-5.4-mini":  {Input: 0.75, Output: 4.50, CacheRead: 0.075},
	"gpt-5.4-nano":  {Input: 0.20, Output: 1.25, CacheRead: 0.02},
	"gpt-5.3-codex": {Input: 1.75, Output: 14.00, CacheRead: 0.175},
	"gpt-5.2-pro":   {Input: 21.00, Output: 168.00},
	"gpt-5.2":       {Input: 1.75, Output: 14.00, CacheRead: 0.175},
	"gpt-5.1":       {Input: 1.25, Output: 10.00, CacheRead: 0.125},
	"gpt-5-pro":     {Input: 15.00, Output: 120.00},
	"gpt-5-mini":    {Input: 0.25, Output: 2.00, CacheRead: 0.025},
	"gpt-5-nano":    {Input: 0.05, Output: 0.40, CacheRead: 0.005},
	"gpt-5":         {Input: 1.25, Output: 10.00, CacheRead: 0.125},
	"gpt-4.1":       {Input: 2.00, Output: 8.00, CacheRead: 0.50},
	"gpt-4.1-mini":  {Input: 0.40, Output: 1.60, CacheRead: 0.10},
	"gpt-4o":        {Input: 2.50, Output: 10.00, CacheRead: 1.25},
	"gpt-4o-mini":   {Input: 0.15, Output: 0.60, CacheRead: 0.075},
	"o3":            {Input: 2.00, Output: 8.00, CacheRead: 0.50},
	"kimi-k3":       {Input: 0.60, Output: 2.50, CacheRead: 0.06},
	// TypeSafe Jev (System One decision model, $42/Btok input, output free).
	// "jev" prefix-matches jev-latest/jev-1.13.0 via the family-prefix fallback.
	// typesafe/jev (bare, Command Code's id) bills $0.04/M input on GOAT+.
	"typesafe/jev-1.13": {Input: 0.042},
	"typesafe/jev":      {Input: 0.04},
	"jev":               {Input: 0.042},
	"minimax-m3":        {Input: 0.30, Output: 1.20, CacheRead: 0.03},
	"qwen3.7-max":       {Input: 0.60, Output: 2.40, CacheRead: 0.06},
	"grok-4.5":          {Input: 3.00, Output: 15.00, CacheRead: 0.30},
}

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	c.Defaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) Defaults() {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8787"
	}
	if c.DBPath == "" {
		c.DBPath = "yardmaster.db"
	}
	// Never silently inject the default "admin" password when SSO is enabled:
	// an unset admin_password stays empty (fail-closed) rather than opening a
	// weak default credential on disk after a dashboard config save.
	if c.AdminPassword == "" && (c.SSO == nil || !c.SSO.Enabled) {
		c.AdminPassword = "admin"
	}
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("must be a valid http(s) URL")
	}
	return nil
}

func (c *Config) Validate() error {
	if c.RetentionDays < 0 {
		return fmt.Errorf("retention_days must be >= 0 (0 = keep forever)")
	}
	if s := c.SSO; s != nil {
		if !s.Enabled && s.DisablePasswordLogin {
			return fmt.Errorf("sso.disable_password_login requires sso.enabled: true")
		}
		if s.Enabled {
			s.ProviderName = strings.TrimSpace(s.ProviderName)
			s.IssuerURL = strings.TrimSpace(s.IssuerURL)
			s.ClientID = strings.TrimSpace(s.ClientID)
			s.RedirectURL = strings.TrimSpace(s.RedirectURL)
			s.GroupsClaim = strings.TrimSpace(s.GroupsClaim)
			s.LogoutURL = strings.TrimSpace(s.LogoutURL)
			if s.IssuerURL == "" {
				return fmt.Errorf("sso.issuer_url is required when sso.enabled is true")
			}
			if err := validateHTTPURL(s.IssuerURL); err != nil {
				return fmt.Errorf("sso.issuer_url %w", err)
			}
			if s.ClientID == "" {
				return fmt.Errorf("sso.client_id is required when sso.enabled is true")
			}
			if s.RedirectURL != "" {
				if err := validateHTTPURL(s.RedirectURL); err != nil {
					return fmt.Errorf("sso.redirect_url %w", err)
				}
			}
			if s.LogoutURL != "" {
				if err := validateHTTPURL(s.LogoutURL); err != nil {
					return fmt.Errorf("sso.logout_url %w", err)
				}
			}
		}
	}
	// affinity: 0 ttl_s means "use the default" (applied lazily by the proxy
	// via EffectiveTTL — left 0 here so Validate stays side-effect-light and
	// Reload-while-running doesn't surprise readers); negative is a config bug
	if a := c.Routing.Affinity; a != nil {
		if a.TTLS < 0 {
			return fmt.Errorf("routing.affinity.ttl_s must be >= 0")
		}
		if a.Enabled && a.Header != "" && strings.TrimSpace(a.Header) != a.Header {
			return fmt.Errorf("routing.affinity.header must not have leading/trailing whitespace")
		}
	}
	names := map[string]bool{}
	for _, p := range c.Providers {
		if p.Name == "" {
			return fmt.Errorf("provider missing name")
		}
		if names[p.Name] {
			return fmt.Errorf("duplicate provider %q", p.Name)
		}
		names[p.Name] = true
		// prefixes may be shared across providers (one preset = several wire
		// entries over one gateway, e.g. Zen) — only the format is validated
		if p.Prefix != "" {
			if !ValidPrefix(p.Prefix) {
				return fmt.Errorf("provider %s: prefix must be 1-12 lowercase letters, digits or hyphens", p.Name)
			}
			// "combo" is the combo virtual-model namespace (Resolve matches
			// combo/<name> before any provider prefix path)
			if p.Prefix == "combo" {
				return fmt.Errorf("provider %s: prefix \"combo\" is reserved for combo models", p.Name)
			}
		}
		if p.BaseURL == "" {
			return fmt.Errorf("provider %s: missing base_url", p.Name)
		}
		// http.Transport dials http/https/socks5 proxy URLs natively; anything
		// else would only fail at dispatch — reject it at load instead
		if p.ProxyURL != "" {
			if u, err := url.Parse(p.ProxyURL); err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5") {
				return fmt.Errorf("provider %s: proxy_url must parse with scheme http|https|socks5", p.Name)
			}
		}
		if p.Wire != "openai" && p.Wire != "anthropic" && p.Wire != "responses" && p.Wire != "classifier" && p.Wire != "gemini" {
			return fmt.Errorf("provider %s: wire must be openai|anthropic|responses|classifier|gemini", p.Name)
		}
		// classifier providers speak /systemone (typed decisions), never chat —
		// a wildcard would resolve any model id onto a wire that can't serve it
		if p.Wire == "classifier" && len(p.Models) == 0 {
			return fmt.Errorf("provider %s: classifier wire requires a curated models list", p.Name)
		}
		if p.Auth.Type == "" {
			p.Auth.Type = "static"
		}
		if p.Auth.Type != "static" && p.Auth.Type != "oauth" {
			return fmt.Errorf("provider %s: auth.type must be static|oauth", p.Name)
		}
		// HeadersTimeoutS is the per-attempt upstream response-header budget.
		// The 300s default predates the Cloudflare (proxy-read-timeout 120s)
		// front door: a first hop allowed 300s could consume the whole client
		// window before failover even gets a chance. 60s matches the retryable
		// half of Cloudflare's window and leaves a full 60s for chain failover.
		if p.HeadersTimeoutS == 0 {
			p.HeadersTimeoutS = 60
		}
		if p.Rotation != "" && p.Rotation != "first" && p.Rotation != "round_robin" {
			return fmt.Errorf("provider %s: rotation must be first|round_robin", p.Name)
		}
		if p.DispatchIntervalMS < 0 {
			return fmt.Errorf("provider %s: dispatch_interval_ms must be >= 0", p.Name)
		}
		if p.DispatchBurst < 0 {
			return fmt.Errorf("provider %s: dispatch_burst must be >= 0", p.Name)
		}
		if p.BodyOverridesMode != "" && p.BodyOverridesMode != "fill" && p.BodyOverridesMode != "override" {
			return fmt.Errorf("provider %s: body_overrides_mode must be fill|override", p.Name)
		}
		if !ValidSubscription(p.Subscription) {
			return fmt.Errorf("provider %s: subscription must be empty|goat|pro|max|free", p.Name)
		}
		if p.Wire == "responses" && p.Auth.Type == "" {
			p.Auth.Type = "static"
		}
		for i, a := range p.Auth.OAuth {
			if a.Name == "" {
				return fmt.Errorf("provider %s: oauth account %d missing name", p.Name, i)
			}
			if a.RefreshTok == "" && a.AccessTok == "" {
				return fmt.Errorf("provider %s: account %s needs refresh_token (or access_token as seed)", p.Name, a.Name)
			}
			if a.TokenEndpoint == "" || a.ClientID == "" {
				ep, cid, ok := AuthKindDefaults(a.Kind)
				if !ok {
					// copilot needs neither (kind: exchange endpoint is baked
					// into the proxy); anything else without defaults must be
					// fully specified — unknown kinds stay legal this way
					if a.Kind == "copilot" {
						continue
					}
					return fmt.Errorf("provider %s: account %s: unknown kind %q — set token_endpoint + client_id, or use kind claude-code|codex", p.Name, a.Name, a.Kind)
				}
				if a.TokenEndpoint == "" {
					a.TokenEndpoint = ep
				}
				if a.ClientID == "" {
					a.ClientID = cid
				}
			}
		}
	}
	pnames := names
	byName := map[string]*Provider{}
	wires := map[string]string{}
	for _, p := range c.Providers {
		byName[p.Name] = p
		wires[p.Name] = p.Wire
	}
	for _, r := range c.Routes {
		if r.Match == "" {
			return fmt.Errorf("route missing match")
		}
		if len(r.Chain) == 0 {
			return fmt.Errorf("route %q needs at least one provider", r.Match)
		}
		for _, n := range r.Chain {
			if !pnames[n] {
				return fmt.Errorf("route %q references unknown provider %q", r.Match, n)
			}
			if wires[n] == "classifier" {
				return fmt.Errorf("route %q: classifier provider %q cannot serve chat routes", r.Match, n)
			}
		}
		// weights are legal whenever the EFFECTIVE strategy is weighted-rr —
		// an empty route strategy inherits routing.strategy, so a route may
		// carry weights while inheriting a global weighted-rr. Missing weights
		// under weighted-rr are fine too: Resolve spreads equally.
		eff := r.Strategy
		if eff == "" {
			eff = c.Routing.Strategy
		}
		if eff != "weighted-rr" && len(r.Weights) > 0 {
			return fmt.Errorf("route %q: weights require strategy weighted-rr (route or routing.strategy)", r.Match)
		}
		if eff == "weighted-rr" && len(r.Weights) > 0 {
			if len(r.Weights) != len(r.Chain) {
				return fmt.Errorf("route %q: weights (%d) must match chain length (%d)", r.Match, len(r.Weights), len(r.Chain))
			}
			for _, w := range r.Weights {
				if w <= 0 {
					return fmt.Errorf("route %q: weights must be > 0", r.Match)
				}
			}
		}
		if r.Strategy != "" && r.Strategy != "priority" && r.Strategy != "weighted-rr" {
			return fmt.Errorf("route %q: strategy must be priority|weighted-rr", r.Match)
		}
	}
	// combos: validate against the same provider set, mirroring route rules
	names2 := map[string]bool{}
	for _, cb := range c.Combos {
		clf := 0 // classifier members; any>0 && <len is a mixed combo → invalid
		if !ValidComboName(cb.Name) {
			return fmt.Errorf("combo %q: name must be 1-64 lowercase letters, digits, dots or hyphens", cb.Name)
		}
		if names2[cb.Name] {
			return fmt.Errorf("duplicate combo %q", cb.Name)
		}
		names2[cb.Name] = true
		if strings.HasPrefix(cb.Model, "combo/") {
			return fmt.Errorf("combo %q: model cannot itself be a combo", cb.Name)
		}
		if len(cb.Members) == 0 {
			return fmt.Errorf("combo %q needs at least one member", cb.Name)
		}
		switch cb.Strategy {
		case "", "priority", "weighted-rr":
		case "adaptive":
			if cb.Type == "decision" || len(cb.Members) < 2 {
				return fmt.Errorf("combo %q: adaptive requires a chat combo with at least two members", cb.Name)
			}
		default:
			return fmt.Errorf("combo %q: strategy must be priority|weighted-rr|adaptive", cb.Name)
		}
		eff := cb.Strategy
		if eff == "" {
			eff = c.Routing.Strategy
		}
		if eff != "weighted-rr" {
			for _, m := range cb.Members {
				if m.Weight != 0 {
					return fmt.Errorf("combo %q: weights require strategy weighted-rr (combo or routing.strategy)", cb.Name)
				}
			}
		}
		for _, m := range cb.Members {
			if !pnames[m.Provider] {
				return fmt.Errorf("combo %q references unknown provider %q", cb.Name, m.Provider)
			}
			if wires[m.Provider] == "classifier" {
				clf++
			}
			for _, lbl := range m.Keys {
				if !comboKeyExists(byName[m.Provider], lbl) {
					return fmt.Errorf("combo %q: provider %s has no key/account labeled %q", cb.Name, m.Provider, lbl)
				}
			}
			// a member without its own model must actually serve the combo's —
			// otherwise the combo silently 404s (curation check skips the member)
			if m.Model == "" && cb.Model != "" {
				p := byName[m.Provider]
				if len(p.Models) > 0 && !slices.Contains(p.Models, cb.Model) && !mapContains(p.ModelMap, cb.Model) {
					return fmt.Errorf("combo %q: provider %s does not serve %q — set the member's model (it curates %q)", cb.Name, m.Provider, cb.Model, p.Models)
				}
			}
			if m.Model == "" && cb.Model == "" {
				return fmt.Errorf("combo %q: member %s needs a model (combo model not set)", cb.Name, m.Provider)
			}
		}
		// Type is the declared intent; membership must match it exactly. A chat
		// combo must have no classifier members (a decision member would resolve
		// requests onto a wire that can't answer), and a decision combo must be
		// all-classifier (otherwise the decision endpoint could hit chat wires).
		switch cb.Type {
		case "", "chat":
			if clf > 0 {
				return fmt.Errorf("combo %q: cannot mix decision (classifier) providers with chat providers", cb.Name)
			}
		case "decision":
			if clf != len(cb.Members) {
				return fmt.Errorf("combo %q: decision type requires every member to be a decision (classifier) provider", cb.Name)
			}
		default:
			return fmt.Errorf("combo %q: type must be chat|decision", cb.Name)
		}
	}
	switch c.Routing.Strategy {
	case "", "priority", "weighted-rr":
	default:
		return fmt.Errorf("routing.strategy must be priority|weighted-rr")
	}
	switch c.Routing.Rotation {
	case "", "first", "round_robin":
	default:
		return fmt.Errorf("routing.rotation must be first|round_robin")
	}
	seen := map[string]bool{}
	for _, k := range c.Keys {
		if k.Key == "" {
			return fmt.Errorf("key entry missing key")
		}
		if seen[k.Key] {
			return fmt.Errorf("duplicate key ...%s", tail(k.Key, 4))
		}
		seen[k.Key] = true
		if len(k.Allow) == 0 {
			k.Allow = []string{"*"}
		}
	}
	return nil
}

// CostFor returns the effective cost for a model (exact, then family prefix, then defaults).
func (c *Config) CostFor(model string) Cost {
	if v, ok := c.Costs[model]; ok {
		return *v
	}
	base := model
	if i := strings.IndexByte(base, '/'); i >= 0 {
		base = base[i+1:]
	}
	if v, ok := c.Costs[base]; ok {
		return *v
	}
	if v, ok := DefaultCosts[model]; ok {
		return *v
	}
	if v, ok := DefaultCosts[base]; ok {
		return *v
	}
	var best *Cost
	bestLen := -1
	for prefix, v := range DefaultCosts {
		if strings.HasPrefix(base, prefix) && len(prefix) > bestLen {
			bestLen = len(prefix)
			best = v
		}
	}
	if best != nil {
		return *best
	}
	return Cost{}
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// GenKey generates an ar- prefixed API key for CLI agents.
func GenKey() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "ar-" + hex.EncodeToString(b)
}

// Save writes the config back as YAML (atomic replace). Dashboard edits
// rewrite the file; comments in hand-written YAML are not preserved.
func (c *Config) Save(path string) error {
	b, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".yardmaster-cfg-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
