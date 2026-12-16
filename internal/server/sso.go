package server

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/bacnh85/yardmaster/internal/config"
	"github.com/bacnh85/yardmaster/internal/store"
)

const (
	oidcTxCookieName = "ar_oidc_tx"
	ssoFlowTTL       = 10 * time.Minute
	ssoMaxConsumedTx = 2048
)

type ssoDiscoveryMeta struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	UserInfoEndpoint      string `json:"userinfo_endpoint,omitempty"`
	EndSessionEndpoint    string `json:"end_session_endpoint,omitempty"`
}

type ssoFlow struct {
	ID          string `json:"i"`
	State       string `json:"s"`
	Nonce       string `json:"n"`
	Verifier    string `json:"v"`
	Next        string `json:"x"`
	RedirectURI string `json:"r"`
	ExpiresAt   int64  `json:"e"`
}

type ssoManager struct {
	mu         sync.Mutex
	cfg        *config.SSOConfig
	provider   *oidc.Provider
	discovery  ssoDiscoveryMeta
	httpClient *http.Client
	txKey      [32]byte
	consumedTx map[string]int64
}

func newSSOHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // SSO metadata/OIDC requests must dial directly so ProxyFromEnvironment cannot bypass DialContext
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if isBlockedMetadataHost(host) {
			return nil, errors.New("blocked metadata host")
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, errors.New("no addresses resolved")
		}
		for _, ip := range ips {
			if isBlockedMetadataIP(ip.IP) {
				return nil, errors.New("blocked metadata IP address")
			}
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
	return &http.Client{
		Timeout:   15 * time.Second,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("unsupported redirect scheme")
			}
			if !validHost(req.URL.Host) || isBlockedMetadataHost(req.URL.Hostname()) {
				return errors.New("blocked redirect target")
			}
			return nil
		},
	}
}

func isBlockedMetadataIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	// AWS IMDSv2 IPv6 endpoint
	if addr == netip.MustParseAddr("fd00:ec2::254") {
		return true
	}
	return false
}

func isBlockedMetadataHost(hostname string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(hostname)), ".")
	if h == "metadata.google.internal" || h == "metadata" {
		return true
	}
	addr, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return true
	}
	// AWS IMDSv2 IPv6 endpoint
	if addr == netip.MustParseAddr("fd00:ec2::254") {
		return true
	}
	return false
}

func newRandomKey32() [32]byte {
	var k [32]byte
	if _, err := rand.Read(k[:]); err != nil {
		panic(err)
	}
	return k
}

func newSSOManager(cfg *config.SSOConfig) *ssoManager {
	return &ssoManager{
		cfg:        cfg.Clone(),
		httpClient: newSSOHTTPClient(),
		txKey:      newRandomKey32(),
		consumedTx: map[string]int64{},
	}
}

func (m *ssoManager) client() *http.Client {
	if m != nil && m.httpClient != nil {
		return m.httpClient
	}
	return newSSOHTTPClient()
}

func (m *ssoManager) Configure(cfg *config.SSOConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prevIssuer, prevClient := "", ""
	if m.cfg != nil {
		prevIssuer = m.cfg.IssuerURL
		prevClient = m.cfg.ClientID
	}
	nextIssuer, nextClient := "", ""
	if cfg != nil {
		nextIssuer = cfg.IssuerURL
		nextClient = cfg.ClientID
	}
	m.cfg = cfg.Clone()
	m.provider = nil
	m.discovery = ssoDiscoveryMeta{}
	// Rotate transaction sealing key when issuer/client changes so stale
	// in-flight cookies from a previous provider cannot cross-replay.
	if prevIssuer != nextIssuer || prevClient != nextClient {
		m.txKey = newRandomKey32()
		m.consumedTx = map[string]int64{}
	}
}

func (m *ssoManager) config() *config.SSOConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg.Clone()
}

func (m *ssoManager) enabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg != nil && m.cfg.Enabled
}

// sealFlow encrypts and authenticates an OIDC transaction flow into an
// opaque cookie value so unauthenticated /admin/auth/login allocates zero state.
func (m *ssoManager) sealFlow(f ssoFlow) (string, error) {
	raw, err := json.Marshal(f)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	key := m.txKey
	m.mu.Unlock()

	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, raw, []byte(oidcTxCookieName))
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// openAndConsumeFlow decrypts the transaction cookie, verifies expiry, and
// records the transaction ID so a callback cannot be replayed.
func (m *ssoManager) openAndConsumeFlow(cookieVal string) (ssoFlow, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(cookieVal)
	if err != nil || len(raw) < 16 {
		return ssoFlow{}, false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	block, err := aes.NewCipher(m.txKey[:])
	if err != nil {
		return ssoFlow{}, false
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return ssoFlow{}, false
	}
	ns := gcm.NonceSize()
	if len(raw) <= ns {
		return ssoFlow{}, false
	}
	plain, err := gcm.Open(nil, raw[:ns], raw[ns:], []byte(oidcTxCookieName))
	if err != nil {
		return ssoFlow{}, false
	}
	var f ssoFlow
	if err := json.Unmarshal(plain, &f); err != nil || f.ID == "" {
		return ssoFlow{}, false
	}
	now := time.Now().Unix()
	if now > f.ExpiresAt {
		return ssoFlow{}, false
	}
	if _, replayed := m.consumedTx[f.ID]; replayed {
		return ssoFlow{}, false
	}
	for id, exp := range m.consumedTx {
		if now > exp {
			delete(m.consumedTx, id)
		}
	}
	if len(m.consumedTx) >= ssoMaxConsumedTx {
		// Evict oldest-expiring entry rather than random.
		var oldestID string
		var oldestExp int64
		first := true
		for id, exp := range m.consumedTx {
			if first || exp < oldestExp {
				oldestID, oldestExp, first = id, exp, false
			}
		}
		if oldestID != "" {
			delete(m.consumedTx, oldestID)
		}
	}
	m.consumedTx[f.ID] = f.ExpiresAt
	return f, true
}

// discover lazily fetches and caches the OIDC provider metadata + JWKS client.
// Never called during startup so a temporarily unreachable IdP cannot block boot.
func (m *ssoManager) discover(ctx context.Context) (*config.SSOConfig, *oidc.Provider, ssoDiscoveryMeta, error) {
	m.mu.Lock()
	cfg := m.cfg.Clone()
	prov := m.provider
	meta := m.discovery
	hc := m.client()
	m.mu.Unlock()

	if cfg == nil || !cfg.Enabled {
		return nil, nil, ssoDiscoveryMeta{}, errors.New("sso is not enabled")
	}
	if prov != nil {
		return cfg, prov, meta, nil
	}

	dctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, hc), 10*time.Second)
	defer cancel()
	discovered, err := oidc.NewProvider(dctx, cfg.IssuerURL)
	if err != nil {
		return cfg, nil, ssoDiscoveryMeta{}, sanitizeDiscoveryErr(cfg.IssuerURL, err)
	}
	var parsed ssoDiscoveryMeta
	_ = discovered.Claims(&parsed)

	m.mu.Lock()
	// Only cache if config has not changed underneath us while discovering.
	if m.cfg != nil && m.cfg.Enabled && m.cfg.IssuerURL == cfg.IssuerURL {
		m.provider = discovered
		m.discovery = parsed
	}
	m.mu.Unlock()
	return cfg, discovered, parsed, nil
}

func (m *ssoManager) TestDiscovery(ctx context.Context, issuerURL string) (ssoDiscoveryMeta, error) {
	issuerURL = strings.TrimSpace(issuerURL)
	if issuerURL == "" {
		return ssoDiscoveryMeta{}, errors.New("issuer_url is required")
	}
	u, err := url.Parse(issuerURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !validHost(u.Host) {
		return ssoDiscoveryMeta{}, errors.New("issuer_url must be a valid http(s) URL")
	}
	if isBlockedMetadataHost(u.Hostname()) {
		return ssoDiscoveryMeta{}, errors.New("issuer_url targets a blocked host")
	}
	dctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, m.client()), 10*time.Second)
	defer cancel()
	prov, err := oidc.NewProvider(dctx, issuerURL)
	if err != nil {
		fmt.Printf("sso: discovery test failed for %s: %v\n", issuerURL, err)
		return ssoDiscoveryMeta{}, sanitizeDiscoveryErr(issuerURL, err)
	}
	var meta ssoDiscoveryMeta
	if err := prov.Claims(&meta); err != nil {
		return ssoDiscoveryMeta{}, errors.New("OIDC discovery document is invalid JSON")
	}
	return meta, nil
}

// sanitizeDiscoveryErr strips upstream response bodies from discovery errors so
// callers never see raw internal HTTP payloads while still getting actionable hints.
func sanitizeDiscoveryErr(issuerURL string, err error) error {
	msg := err.Error()
	hint := ""
	switch {
	case strings.Contains(msg, "did not match"):
		hint = " (issuer in discovery document must exactly match issuer_url, including trailing slash)"
	case strings.Contains(msg, "404 Not Found") || strings.Contains(msg, "status 404"):
		if strings.HasSuffix(issuerURL, "/") {
			hint = " (404 Not Found — check whether your provider's issuer omits the trailing slash)"
		} else {
			hint = " (404 Not Found — check the issuer URL)"
		}
	}
	// Strip body snippet that go-oidc appends after ": <status>: <body>"
	if idx := strings.Index(msg, ": {"); idx > 0 {
		msg = msg[:idx]
	} else if idx := strings.Index(msg, ": <"); idx > 0 {
		msg = msg[:idx]
	}
	if len(msg) > 160 {
		msg = msg[:160] + "…"
	}
	return fmt.Errorf("OIDC discovery failed for %s: %s%s", issuerURL, msg, hint)
}

func sanitizeNext(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.Contains(raw, `\`) {
		return "/"
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return "/"
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return "/"
	}
	if strings.HasPrefix(u.Path, "/admin/auth/") {
		return "/"
	}
	return raw
}

func firstHeaderToken(v string) string {
	if i := strings.IndexByte(v, ','); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}

func validHost(host string) bool {
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\@?#") {
		return false
	}
	u, err := url.Parse("http://" + host)
	if err != nil || u.Host != host || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	h := u.Hostname()
	if h == "" {
		return false
	}
	if p := u.Port(); p != "" {
		if _, err := net.LookupPort("tcp", p); err != nil {
			return false
		}
	}
	return true
}

// isRequestHTTPS reports whether this HTTP request arrived over HTTPS (either
// direct TLS or via a trusted reverse proxy when sso.trust_proxy is enabled).
func isRequestHTTPS(r *http.Request, cfg *config.SSOConfig) bool {
	if r.TLS != nil {
		return true
	}
	if cfg != nil && cfg.TrustProxy && strings.EqualFold(firstHeaderToken(r.Header.Get("X-Forwarded-Proto")), "https") {
		return true
	}
	return false
}

// isOIDCCookieSecure sets Secure on the short-lived ar_oidc_tx cookie when the
// request is HTTPS or the configured OIDC redirect_url targets https://.
func isOIDCCookieSecure(r *http.Request, cfg *config.SSOConfig) bool {
	if isRequestHTTPS(r, cfg) {
		return true
	}
	return cfg != nil && cfg.Enabled && strings.HasPrefix(strings.ToLower(cfg.RedirectURL), "https://")
}

func requestHost(r *http.Request, trustProxy bool) string {
	host := ""
	if trustProxy {
		host = firstHeaderToken(r.Header.Get("X-Forwarded-Host"))
	}
	if host == "" {
		host = r.Host
	}
	if !validHost(host) {
		return ""
	}
	return host
}

func resolveRedirectURI(r *http.Request, cfg *config.SSOConfig) string {
	if cfg != nil && cfg.RedirectURL != "" {
		return cfg.RedirectURL
	}
	trustProxy := cfg != nil && cfg.TrustProxy
	host := requestHost(r, trustProxy)
	if host == "" {
		return ""
	}
	scheme := "http"
	if isRequestHTTPS(r, cfg) {
		scheme = "https"
	}
	return scheme + "://" + host + "/admin/auth/callback"
}

type ssoClaims struct {
	Subject           string
	Email             string
	EmailVerified     *bool
	Name              string
	PreferredUsername string
	Groups            []string
	HasGroupsClaim    bool
}

func parseEmailVerified(v any) *bool {
	switch x := v.(type) {
	case bool:
		b := x
		return &b
	case string:
		b := strings.EqualFold(strings.TrimSpace(x), "true")
		return &b
	default:
		// Any other present non-boolean value fails closed.
		b := false
		return &b
	}
}

func extractClaimsFromMap(raw map[string]any, groupsClaim string) ssoClaims {
	var out ssoClaims
	if v, ok := raw["sub"].(string); ok {
		out.Subject = v
	}
	if v, ok := raw["email"].(string); ok {
		out.Email = strings.TrimSpace(v)
	}
	if v, ok := raw["email_verified"]; ok && v != nil {
		out.EmailVerified = parseEmailVerified(v)
	}
	if v, ok := raw["name"].(string); ok {
		out.Name = strings.TrimSpace(v)
	}
	if v, ok := raw["preferred_username"].(string); ok {
		out.PreferredUsername = strings.TrimSpace(v)
	}
	if gRaw, ok := raw[groupsClaim]; ok && gRaw != nil {
		out.HasGroupsClaim = true
		out.Groups = parseGroupClaim(gRaw)
	}
	return out
}

func parseGroupClaim(v any) []string {
	var out []string
	switch x := v.(type) {
	case []string:
		for _, s := range x {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	case []any:
		for _, item := range x {
			if s, ok := item.(string); ok {
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
			}
		}
	case string:
		for _, part := range strings.Split(x, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func mergeClaims(base, extra ssoClaims) ssoClaims {
	if base.Email == "" && extra.Email != "" {
		base.Email = extra.Email
		base.EmailVerified = extra.EmailVerified
	} else if base.EmailVerified == nil && extra.EmailVerified != nil &&
		(extra.Email == "" || strings.EqualFold(base.Email, extra.Email)) {
		base.EmailVerified = extra.EmailVerified
	}
	if base.Name == "" && extra.Name != "" {
		base.Name = extra.Name
	}
	if base.PreferredUsername == "" && extra.PreferredUsername != "" {
		base.PreferredUsername = extra.PreferredUsername
	}
	if !base.HasGroupsClaim && extra.HasGroupsClaim {
		base.HasGroupsClaim = true
		base.Groups = extra.Groups
	}
	return base
}

func authorizeClaims(cfg *config.SSOConfig, c ssoClaims) bool {
	if cfg == nil {
		return false
	}
	if len(cfg.AllowedEmails) == 0 && len(cfg.AllowedGroups) == 0 {
		return true
	}
	emailAllowed := false
	if len(cfg.AllowedEmails) > 0 && c.Email != "" && c.EmailVerified != nil && *c.EmailVerified {
		for _, allowed := range cfg.AllowedEmails {
			if strings.EqualFold(strings.TrimSpace(allowed), c.Email) {
				emailAllowed = true
				break
			}
		}
	}
	groupAllowed := false
	if len(cfg.AllowedGroups) > 0 && len(c.Groups) > 0 {
		for _, userGroup := range c.Groups {
			for _, allowed := range cfg.AllowedGroups {
				if strings.TrimSpace(allowed) == userGroup {
					groupAllowed = true
					break
				}
			}
			if groupAllowed {
				break
			}
		}
	}
	return emailAllowed || groupAllowed
}

func (s *Server) passwordLoginDisabled() bool {
	if s.sso == nil {
		return false
	}
	cfg := s.sso.config()
	return cfg != nil && cfg.Enabled && cfg.DisablePasswordLogin
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	sess, authed := s.currentSession(r)
	cfg := (*config.SSOConfig)(nil)
	if s.sso != nil {
		cfg = s.sso.config()
	}
	ssoEnabled := cfg != nil && cfg.Enabled
	pwDisabled := cfg != nil && cfg.Enabled && cfg.DisablePasswordLogin

	resp := map[string]any{
		"authenticated":     authed,
		"password_enabled":  !pwDisabled && s.hasAdminPass(),
		"sso_enabled":       ssoEnabled,
		"sso_provider_name": cfg.EffectiveProviderName(),
		"sso_auto_redirect": ssoEnabled && cfg.AutoRedirect,
	}
	if authed {
		resp["auth_type"] = sess.AuthType
		if sess.Name != "" || sess.Email != "" {
			resp["user"] = map[string]any{
				"name":  sess.Name,
				"email": sess.Email,
			}
		}
	}
	writeJSONBody(w, resp)
}

func (s *Server) handleSSOLogin(w http.ResponseWriter, r *http.Request) {
	if s.sso == nil || !s.sso.enabled() {
		http.NotFound(w, r)
		return
	}
	cfg, prov, _, err := s.sso.discover(r.Context())
	if err != nil {
		fmt.Printf("sso: login discovery failed: %v\n", err)
		http.Redirect(w, r, "/?auth_error=oidc_error", http.StatusFound)
		return
	}
	redirectURI := resolveRedirectURI(r, cfg)
	if redirectURI == "" {
		fmt.Printf("sso: login failed: could not resolve redirect_uri (host=%q)\n", r.Host)
		http.Redirect(w, r, "/?auth_error=oidc_error", http.StatusFound)
		return
	}

	flow := ssoFlow{
		ID:          randHex(16),
		State:       randHex(16),
		Nonce:       randHex(16),
		Verifier:    oauth2.GenerateVerifier(),
		Next:        sanitizeNext(r.URL.Query().Get("next")),
		RedirectURI: redirectURI,
		ExpiresAt:   time.Now().Add(ssoFlowTTL).Unix(),
	}
	sealed, err := s.sso.sealFlow(flow)
	if err != nil {
		fmt.Printf("sso: seal flow failed: %v\n", err)
		http.Redirect(w, r, "/?auth_error=oidc_error", http.StatusFound)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     oidcTxCookieName,
		Value:    sealed,
		Path:     "/admin/auth",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isOIDCCookieSecure(r, cfg),
		MaxAge:   int(ssoFlowTTL.Seconds()),
	})

	secret, _ := cfg.EffectiveClientSecret()
	ep := prov.Endpoint()
	if secret == "" {
		// Public PKCE clients authenticate via form params, never HTTP Basic with empty secret.
		ep.AuthStyle = oauth2.AuthStyleInParams
	}
	oauthCfg := oauth2.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: secret,
		Endpoint:     ep,
		RedirectURL:  redirectURI,
		Scopes:       cfg.EffectiveScopes(),
	}
	authURL := oauthCfg.AuthCodeURL(
		flow.State,
		oidc.Nonce(flow.Nonce),
		oauth2.S256ChallengeOption(flow.Verifier),
	)
	http.Redirect(w, r, authURL, http.StatusFound)
}

func clearOIDCTxCookie(w http.ResponseWriter, r *http.Request, cfg *config.SSOConfig) {
	http.SetCookie(w, &http.Cookie{
		Name:     oidcTxCookieName,
		Value:    "",
		Path:     "/admin/auth",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isOIDCCookieSecure(r, cfg),
		MaxAge:   -1,
	})
}

func (s *Server) handleSSOCallback(w http.ResponseWriter, r *http.Request) {
	if s.sso == nil || !s.sso.enabled() {
		http.NotFound(w, r)
		return
	}
	cfg := s.sso.config()
	clearOIDCTxCookie(w, r, cfg)

	q := r.URL.Query()
	if errCode := q.Get("error"); errCode != "" {
		desc := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(q.Get("error_description")), "\r", " "), "\n", " ")
		if len(desc) > 200 {
			desc = desc[:200] + "…"
		}
		fmt.Printf("sso: IdP returned error=%q description=%q\n", errCode, desc)
		switch errCode {
		case "access_denied":
			http.Redirect(w, r, "/?auth_error=access_denied", http.StatusFound)
		case "invalid_request":
			http.Redirect(w, r, "/?auth_error=invalid_request", http.StatusFound)
		default:
			http.Redirect(w, r, "/?auth_error=oidc_error", http.StatusFound)
		}
		return
	}

	txCookie, err := r.Cookie(oidcTxCookieName)
	if err != nil || txCookie.Value == "" {
		fmt.Printf("sso: callback missing %s cookie\n", oidcTxCookieName)
		http.Redirect(w, r, "/?auth_error=invalid_state", http.StatusFound)
		return
	}
	flow, ok := s.sso.openAndConsumeFlow(txCookie.Value)
	stateParam := q.Get("state")
	if !ok || stateParam == "" || subtle.ConstantTimeCompare([]byte(stateParam), []byte(flow.State)) != 1 {
		fmt.Printf("sso: callback invalid or replayed state/flow\n")
		http.Redirect(w, r, "/?auth_error=invalid_state", http.StatusFound)
		return
	}
	code := q.Get("code")
	if code == "" {
		fmt.Printf("sso: callback missing authorization code\n")
		http.Redirect(w, r, "/?auth_error=oidc_error", http.StatusFound)
		return
	}

	cfg, prov, _, err := s.sso.discover(r.Context())
	if err != nil {
		fmt.Printf("sso: callback discovery failed: %v\n", err)
		http.Redirect(w, r, "/?auth_error=oidc_error", http.StatusFound)
		return
	}

	secret, _ := cfg.EffectiveClientSecret()
	ep := prov.Endpoint()
	if secret == "" {
		ep.AuthStyle = oauth2.AuthStyleInParams
	}
	oauthCfg := oauth2.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: secret,
		Endpoint:     ep,
		RedirectURL:  flow.RedirectURI,
		Scopes:       cfg.EffectiveScopes(),
	}

	exCtx, cancel := context.WithTimeout(oidc.ClientContext(r.Context(), s.sso.client()), 15*time.Second)
	defer cancel()

	tok, err := oauthCfg.Exchange(exCtx, code, oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		fmt.Printf("sso: token exchange failed: %v\n", err)
		http.Redirect(w, r, "/?auth_error=oidc_error", http.StatusFound)
		return
	}
	rawIDToken, ok := tok.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		fmt.Printf("sso: token response missing id_token\n")
		http.Redirect(w, r, "/?auth_error=oidc_error", http.StatusFound)
		return
	}

	verifier := prov.Verifier(&oidc.Config{ClientID: cfg.ClientID})
	idToken, err := verifier.Verify(exCtx, rawIDToken)
	if err != nil {
		fmt.Printf("sso: id_token verification failed: %v\n", err)
		http.Redirect(w, r, "/?auth_error=oidc_error", http.StatusFound)
		return
	}
	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(flow.Nonce)) != 1 {
		fmt.Printf("sso: id_token nonce mismatch\n")
		http.Redirect(w, r, "/?auth_error=invalid_state", http.StatusFound)
		return
	}

	var rawClaims map[string]any
	if err := idToken.Claims(&rawClaims); err != nil {
		fmt.Printf("sso: decode id_token claims failed: %v\n", err)
		http.Redirect(w, r, "/?auth_error=oidc_error", http.StatusFound)
		return
	}
	groupsClaim := cfg.EffectiveGroupsClaim()
	claims := extractClaimsFromMap(rawClaims, groupsClaim)
	if claims.Subject == "" {
		claims.Subject = idToken.Subject
	}

	needUserInfo := claims.Email == "" ||
		(len(cfg.AllowedEmails) > 0 && claims.EmailVerified == nil) ||
		(len(cfg.AllowedGroups) > 0 && !claims.HasGroupsClaim)
	if needUserInfo {
		ui, err := prov.UserInfo(exCtx, oauth2.StaticTokenSource(tok))
		if err != nil {
			fmt.Printf("sso: userinfo fetch failed: %v\n", err)
		} else if ui.Subject != idToken.Subject {
			fmt.Printf("sso: userinfo subject mismatch (%q != %q)\n", ui.Subject, idToken.Subject)
		} else {
			var uiRaw map[string]any
			if ui.Claims(&uiRaw) == nil {
				claims = mergeClaims(claims, extractClaimsFromMap(uiRaw, groupsClaim))
			}
		}
	}

	if !authorizeClaims(cfg, claims) {
		fmt.Printf("sso: user sub=%q email=%q denied by allowlist\n", claims.Subject, claims.Email)
		http.Redirect(w, r, "/?auth_error=unauthorized", http.StatusFound)
		return
	}

	displayName := claims.Name
	if displayName == "" {
		displayName = claims.PreferredUsername
	}
	if displayName == "" {
		displayName = claims.Email
	}
	if displayName == "" {
		displayName = claims.Subject
	}

	if err := s.issueSession(w, r, store.AdminSession{
		AuthType: "oidc",
		Subject:  claims.Subject,
		Email:    claims.Email,
		Name:     displayName,
	}); err != nil {
		fmt.Printf("sso: issue session failed: %v\n", err)
		http.Redirect(w, r, "/?auth_error=oidc_error", http.StatusFound)
		return
	}

	http.Redirect(w, r, sanitizeNext(flow.Next), http.StatusFound)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie("ar_admin"); err == nil && c.Value != "" {
		if !s.checkSameOrigin(r) {
			http.Error(w, "forbidden (origin mismatch)", 403)
			return
		}
		h := sessionTokenHash(c.Value)
		s.adminMu.Lock()
		delete(s.sessions, h)
		s.adminMu.Unlock()
		if s.Store != nil {
			_ = s.Store.DeleteAdminSession(h)
		}
	}
	var cfg *config.SSOConfig
	if s.sso != nil {
		cfg = s.sso.config()
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "ar_admin",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isRequestHTTPS(r, cfg),
		MaxAge:   -1,
	})
	resp := map[string]any{"ok": true}
	if cfg != nil && cfg.Enabled && cfg.LogoutURL != "" {
		resp["logout_url"] = cfg.LogoutURL
	}
	writeJSONBody(w, resp)
}

type ssoForm struct {
	Enabled              bool     `json:"enabled"`
	ProviderName         string   `json:"provider_name"`
	IssuerURL            string   `json:"issuer_url"`
	ClientID             string   `json:"client_id"`
	ClientSecret         *string  `json:"client_secret"`
	ClearClientSecret    bool     `json:"clear_client_secret"`
	RedirectURL          string   `json:"redirect_url"`
	Scopes               []string `json:"scopes"`
	AllowedEmails        []string `json:"allowed_emails"`
	AllowedGroups        []string `json:"allowed_groups"`
	GroupsClaim          string   `json:"groups_claim"`
	DisablePasswordLogin bool     `json:"disable_password_login"`
	AutoRedirect         bool     `json:"auto_redirect"`
	TrustProxy           bool     `json:"trust_proxy"`
	LogoutURL            string   `json:"logout_url"`
}

func cleanStringList(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (s *Server) handleSSOSave(w http.ResponseWriter, r *http.Request) {
	var req ssoForm
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "bad json", 400)
		return
	}
	if req.DisablePasswordLogin {
		if !req.Enabled {
			http.Error(w, "disable_password_login requires enabled: true", 400)
			return
		}
		if _, err := s.sso.TestDiscovery(r.Context(), req.IssuerURL); err != nil {
			http.Error(w, "cannot disable password login before OIDC discovery succeeds: "+err.Error(), 400)
			return
		}
	}

	var disablePWChanged, ssoDisabled bool
	if !s.mutate(w, func(c *config.Config) error {
		prevSecret := ""
		prevDisabled := false
		prevEnabled := false
		if c.SSO != nil {
			prevSecret = c.SSO.ClientSecret
			prevDisabled = c.SSO.Enabled && c.SSO.DisablePasswordLogin
			prevEnabled = c.SSO.Enabled
		}
		if prevDisabled && (!req.Enabled || !req.DisablePasswordLogin) && c.AdminPassword == "" {
			return errors.New("cannot re-enable password login: set admin_password in config.yaml first")
		}
		secret := prevSecret
		if req.ClearClientSecret {
			secret = ""
		} else if req.ClientSecret != nil && *req.ClientSecret != "" {
			secret = *req.ClientSecret
		}
		c.SSO = &config.SSOConfig{
			Enabled:              req.Enabled,
			ProviderName:         strings.TrimSpace(req.ProviderName),
			IssuerURL:            strings.TrimSpace(req.IssuerURL),
			ClientID:             strings.TrimSpace(req.ClientID),
			ClientSecret:         secret,
			RedirectURL:          strings.TrimSpace(req.RedirectURL),
			Scopes:               cleanStringList(req.Scopes),
			AllowedEmails:        cleanStringList(req.AllowedEmails),
			AllowedGroups:        cleanStringList(req.AllowedGroups),
			GroupsClaim:          strings.TrimSpace(req.GroupsClaim),
			DisablePasswordLogin: req.DisablePasswordLogin,
			AutoRedirect:         req.AutoRedirect,
			TrustProxy:           req.TrustProxy,
			LogoutURL:            strings.TrimSpace(req.LogoutURL),
		}
		disablePWChanged = req.Enabled && req.DisablePasswordLogin && !prevDisabled
		ssoDisabled = prevEnabled && !req.Enabled
		return nil
	}) {
		return
	}
	if disablePWChanged {
		s.revokeSessionsByType("password")
	}
	if ssoDisabled {
		s.revokeSessionsByType("oidc")
	}
	writeJSONBody(w, map[string]any{"ok": true})
}

func (s *Server) handleSSOTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IssuerURL string `json:"issuer_url"`
	}
	err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	if err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "bad json", 400)
		return
	}
	issuer := strings.TrimSpace(req.IssuerURL)
	if issuer == "" && s.sso != nil {
		if cfg := s.sso.config(); cfg != nil {
			issuer = cfg.IssuerURL
		}
	}
	meta, err := s.sso.TestDiscovery(r.Context(), issuer)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	writeJSONBody(w, map[string]any{
		"ok":                     true,
		"issuer":                 meta.Issuer,
		"authorization_endpoint": meta.AuthorizationEndpoint,
		"token_endpoint":         meta.TokenEndpoint,
		"jwks_uri":               meta.JWKSURI,
		"userinfo_endpoint":      meta.UserInfoEndpoint,
		"end_session_endpoint":   meta.EndSessionEndpoint,
	})
}

func (s *Server) redactedSSO(r *http.Request) map[string]any {
	var cfg *config.SSOConfig
	if s.sso != nil {
		cfg = s.sso.config()
	}
	if cfg == nil {
		cfg = &config.SSOConfig{}
	}
	sec, fromEnv := cfg.EffectiveClientSecret()
	return map[string]any{
		"enabled":                cfg.Enabled,
		"provider_name":          cfg.ProviderName,
		"issuer_url":             cfg.IssuerURL,
		"client_id":              cfg.ClientID,
		"has_client_secret":      sec != "",
		"client_secret_from_env": fromEnv,
		"redirect_url":           cfg.RedirectURL,
		"callback_url":           resolveRedirectURI(r, cfg),
		"scopes":                 nonNil(cfg.Scopes),
		"allowed_emails":         nonNil(cfg.AllowedEmails),
		"allowed_groups":         nonNil(cfg.AllowedGroups),
		"groups_claim":           cfg.GroupsClaim,
		"disable_password_login": cfg.DisablePasswordLogin,
		"auto_redirect":          cfg.AutoRedirect,
		"trust_proxy":            cfg.TrustProxy,
		"logout_url":             cfg.LogoutURL,
	}
}
