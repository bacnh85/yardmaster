import { useEffect, useRef, useState } from "react";
import { get, post, put, RouteRow, type SSOConfigView, type SSODiscoveryResult } from "../api";
import { copyText } from "../clipboard";
import { ErrorBanner, PageHead, Skeleton, toast } from "../components";
import { IconX } from "../icons";

interface Cfg {
  listen: string; db_path: string; retention_days?: number;
  providers?: unknown[]; routes?: RouteRow[];
  routing?: { strategy?: string; rotation?: string };
  sso?: SSOConfigView;
}

interface SSODraft {
  enabled: boolean;
  provider_name: string;
  issuer_url: string;
  client_id: string;
  client_secret: string;
  clear_client_secret: boolean;
  redirect_url: string;
  scopes: string;
  allowed_emails: string;
  allowed_groups: string;
  groups_claim: string;
  disable_password_login: boolean;
  auto_redirect: boolean;
  trust_proxy: boolean;
  logout_url: string;
}

const ssoDraftOf = (s?: SSOConfigView): SSODraft => ({
  enabled: Boolean(s?.enabled),
  provider_name: s?.provider_name ?? "",
  issuer_url: s?.issuer_url ?? "",
  client_id: s?.client_id ?? "",
  client_secret: "",
  clear_client_secret: false,
  redirect_url: s?.redirect_url ?? "",
  scopes: (s?.scopes ?? []).join(", "),
  allowed_emails: (s?.allowed_emails ?? []).join(", "),
  allowed_groups: (s?.allowed_groups ?? []).join(", "),
  groups_claim: s?.groups_claim ?? "",
  disable_password_login: Boolean(s?.disable_password_login),
  auto_redirect: Boolean(s?.auto_redirect),
  trust_proxy: Boolean(s?.trust_proxy),
  logout_url: s?.logout_url ?? "",
});

const splitCSV = (v: string): string[] =>
  v.split(/[,\n]/).map((s) => s.trim()).filter(Boolean);

interface RouteDraft {
  match: string; chain: string; strategy: string; weights: string;
}

const draftOf = (r: RouteRow): RouteDraft => ({
  match: r.match,
  chain: r.chain.join(", "),
  strategy: r.strategy === "weighted-rr" ? "weighted-rr" : r.strategy === "priority" ? "priority" : "",
  weights: (r.weights ?? []).join(", "),
});

const parseDraft = (d: RouteDraft): RouteRow => {
  const weights = d.weights.split(",").map((s) => parseInt(s.trim(), 10)).filter((n) => Number.isFinite(n) && n > 0);
  return {
    match: d.match.trim(),
    chain: d.chain.split(",").map((s) => s.trim()).filter(Boolean),
    ...(d.strategy === "weighted-rr" ? { strategy: "weighted-rr" } : d.strategy === "priority" ? { strategy: "priority" } : {}),
    // weights survive an inherit strategy — legal when routing.strategy is weighted-rr
    ...(weights.length > 0 ? { weights } : {}),
  };
};

export function SettingsTab() {
  const [cfg, setCfg] = useState<Cfg | null>(null);
  const [routes, setRoutes] = useState<RouteDraft[] | null>(null);
  const [gStrategy, setGStrategy] = useState("");
  const [gRotation, setGRotation] = useState("");
  const [retention, setRetention] = useState(0);
  const [sso, setSso] = useState<SSODraft>(() => ssoDraftOf());
  const [ssoTestRes, setSsoTestRes] = useState<SSODiscoveryResult | null>(null);
  const [ssoTestErr, setSsoTestErr] = useState("");
  const [ssoTesting, setSsoTesting] = useState(false);
  const [err, setErr] = useState("");
  const [msg, setMsg] = useState("");
  const [msgErr, setMsgErr] = useState(false);
  const [busy, setBusy] = useState(false);
  const mountedRef = useRef(true);
  const ssoTestSeq = useRef(0);
  const msgTimer = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => () => {
    mountedRef.current = false;
    ssoTestSeq.current++;
    if (msgTimer.current) clearTimeout(msgTimer.current);
  }, []);

  const load = () => get("config").then((c: Cfg) => {
    setCfg(c);
    setRoutes((c.routes ?? []).map(draftOf));
    setGStrategy(c.routing?.strategy === "weighted-rr" ? "weighted-rr" : "");
    setGRotation(c.routing?.rotation === "round_robin" ? "round_robin" : "");
    setRetention(c.retention_days ?? 0);
    setSso(ssoDraftOf(c.sso));
    setErr("");
  }).catch((e: unknown) => setErr(String(e instanceof Error ? e.message : e)));
  useEffect(() => { load(); }, []);

  const reload = async () => {
    setBusy(true);
    setMsg("");
    setMsgErr(false);
    if (msgTimer.current) {
      clearTimeout(msgTimer.current);
      msgTimer.current = null;
    }
    try {
      await post("reload");
      if (!mountedRef.current) return;
      setMsg("config reloaded");
      setMsgErr(false);
      toast("config reloaded");
      await load();
    } catch (e: unknown) {
      if (!mountedRef.current) return;
      const m = String(e instanceof Error ? e.message : e) || "reload failed";
      setMsg(m);
      setMsgErr(true);
      toast(m, "err");
    } finally {
      if (mountedRef.current) {
        setBusy(false);
        msgTimer.current = setTimeout(() => { setMsg(""); setMsgErr(false); msgTimer.current = null; }, 3000);
      }
    }
  };

  const setRoute = (i: number, patch: Partial<RouteDraft>) =>
    setRoutes((rs) => rs && rs.map((r, j) => (j === i ? { ...r, ...patch } : r)));

  const saveRouting = async () => {
    setBusy(true);
    try {
      await put("routing", { strategy: gStrategy, rotation: gRotation });
      toast("routing defaults saved");
      await load();
    } catch (e) {
      toast(String(e instanceof Error ? e.message : e), "err");
    } finally { setBusy(false); }
  };

  const saveRetention = async () => {
    setBusy(true);
    try {
      await put("retention", { days: retention });
      toast("request history setting saved");
      await load();
    } catch (e) {
      toast(String(e instanceof Error ? e.message : e), "err");
    } finally { setBusy(false); }
  };

  const patchSso = (patch: Partial<SSODraft>) => setSso((prev) => ({ ...prev, ...patch }));

  const testSsoDiscovery = async () => {
    const seq = ++ssoTestSeq.current;
    setSsoTesting(true);
    setSsoTestErr("");
    setSsoTestRes(null);
    try {
      const res = await post("sso/test", { issuer_url: sso.issuer_url }) as SSODiscoveryResult;
      if (seq === ssoTestSeq.current) setSsoTestRes(res);
    } catch (e) {
      if (seq === ssoTestSeq.current) setSsoTestErr(String(e instanceof Error ? e.message : e));
    } finally {
      if (seq === ssoTestSeq.current) setSsoTesting(false);
    }
  };

  const saveSso = async () => {
    setBusy(true);
    try {
      const payload: Record<string, unknown> = {
        enabled: sso.enabled,
        provider_name: sso.provider_name.trim(),
        issuer_url: sso.issuer_url.trim(),
        client_id: sso.client_id.trim(),
        clear_client_secret: sso.clear_client_secret,
        redirect_url: sso.redirect_url.trim(),
        scopes: splitCSV(sso.scopes),
        allowed_emails: splitCSV(sso.allowed_emails),
        allowed_groups: splitCSV(sso.allowed_groups),
        groups_claim: sso.groups_claim.trim(),
        disable_password_login: sso.enabled && sso.disable_password_login,
        auto_redirect: sso.enabled && sso.auto_redirect,
        trust_proxy: sso.trust_proxy,
        logout_url: sso.logout_url.trim(),
      };
      if (sso.client_secret !== "") {
        payload.client_secret = sso.client_secret;
      }
      await put("sso", payload);
      toast("SSO settings saved");
      await load();
    } catch (e) {
      toast(String(e instanceof Error ? e.message : e), "err");
    } finally { setBusy(false); }
  };

  const saveRoutes = async () => {
    if (!routes) return;
    setBusy(true);
    try {
      await put("routes", routes.map(parseDraft));
      toast("routes saved");
      await load();
    } catch (e) {
      toast(String(e instanceof Error ? e.message : e), "err");
    } finally { setBusy(false); }
  };

  const routesDirty = () => {
    if (!cfg || !routes) return false;
    const orig = (cfg.routes ?? []).map(draftOf);
    return JSON.stringify(orig) !== JSON.stringify(routes);
  };
  const routingDirty = () =>
    (cfg?.routing?.strategy ?? "") !== gStrategy || (cfg?.routing?.rotation ?? "") !== gRotation;
  const retentionDirty = () => (cfg?.retention_days ?? 0) !== retention;
  const ssoDirty = () => {
    if (!cfg) return false;
    return JSON.stringify(ssoDraftOf(cfg.sso)) !== JSON.stringify(sso);
  };
  const callbackHint = sso.redirect_url.trim() || cfg?.sso?.callback_url || `${location.origin}/admin/auth/callback`;
  const secretPlaceholder = cfg?.sso?.client_secret_from_env
    ? "set via YARDMASTER_SSO_CLIENT_SECRET"
    : cfg?.sso?.has_client_secret
      ? "saved (leave blank to keep)"
      : "optional for public PKCE clients";
  // a route's weights matter when it opts into weighted-rr itself or inherits it globally
  const effWeighted = (r: RouteDraft) => r.strategy === "weighted-rr" || (r.strategy === "" && gStrategy === "weighted-rr");

  return (
    <>
      <PageHead title="Settings" desc="Global routing defaults, routes, live configuration (redacted), and reload" />
      {err && <ErrorBanner msg={err} onRetry={load} />}
      {!cfg && !err ? (
        <div className="card"><Skeleton h={200} w="100%" /></div>
      ) : cfg && (
        <>
          <div className="card" style={{ marginBottom: 16 }}>
            <h3>Global routing</h3>
            <div className="faint" style={{ marginBottom: 8 }}>
              defaults every route and provider inherits; per-route and per-provider settings override these.
            </div>
            <div className="form-grid">
              <div className="field">
                <label htmlFor="gr-strategy">route strategy</label>
                <select id="gr-strategy" value={gStrategy} onChange={(e) => setGStrategy(e.target.value)}>
                  <option value="">priority (default)</option>
                  <option value="weighted-rr">weighted-rr</option>
                </select>
                <div className="field-hint">priority = try chain top-down · weighted-rr = spread by weights</div>
              </div>
              <div className="field">
                <label htmlFor="gr-rotation">key rotation</label>
                <select id="gr-rotation" value={gRotation} onChange={(e) => setGRotation(e.target.value)}>
                  <option value="">first (default)</option>
                  <option value="round_robin">round robin</option>
                </select>
                <div className="field-hint">which key/account starts each request on multi-key providers</div>
              </div>
            </div>
            <div className="row" style={{ marginTop: 10 }}>
              <button className="btn primary" onClick={saveRouting} disabled={busy || !routingDirty()}>
                {busy ? "saving…" : "Save routing"}
              </button>
            </div>
          </div>

          <div className="card" style={{ marginBottom: 16 }}>
            <h3>Request history</h3>
            <div className="form-grid">
              <div className="field">
                <label htmlFor="retention-days">keep requests for</label>
                <select id="retention-days" value={retention}
                  onChange={(e) => setRetention(parseInt(e.target.value, 10))}>
                  <option value={0}>keep forever (default)</option>
                  <option value={1}>1 day</option>
                  <option value={7}>1 week</option>
                  <option value={30}>30 days</option>
                  <option value={90}>90 days</option>
                </select>
                <div className="field-hint">
                  request rows older than this are pruned hourly — keeps the database small.
                  changing this only affects future pruning; deleted history is gone.
                </div>
              </div>
            </div>
            <div className="row" style={{ marginTop: 10 }}>
              <button className="btn primary" onClick={saveRetention} disabled={busy || !retentionDirty()}>
                {busy ? "saving…" : "Save request history"}
              </button>
            </div>
          </div>

          <div className="card" style={{ marginBottom: 16 }}>
            <h3>Single Sign-On (OIDC)</h3>
            <div className="faint" style={{ marginBottom: 8 }}>
              authenticate dashboard admins via Pocket ID or any OpenID Connect provider. API keys (<span className="mono">/v1/*</span>) are unaffected.
            </div>
            <div className="row wrap" style={{ marginBottom: 12, gap: 16 }}>
              <label className="checkbox">
                <input id="sso-enabled" type="checkbox" checked={sso.enabled}
                  onChange={(e) => patchSso({
                    enabled: e.target.checked,
                    ...(e.target.checked ? {} : { disable_password_login: false, auto_redirect: false }),
                  })} />
                <span>Enable OIDC SSO</span>
              </label>
              <label className="checkbox">
                <input id="sso-auto-redirect" type="checkbox" checked={sso.auto_redirect}
                  disabled={!sso.enabled}
                  onChange={(e) => patchSso({ auto_redirect: e.target.checked })} />
                <span>Auto-redirect to SSO</span>
              </label>
              <label className="checkbox">
                <input id="sso-disable-pw" type="checkbox" checked={sso.disable_password_login}
                  disabled={!sso.enabled}
                  onChange={(e) => patchSso({ disable_password_login: e.target.checked })} />
                <span>Disable password login</span>
              </label>
              <label className="checkbox">
                <input id="sso-trust-proxy" type="checkbox" checked={sso.trust_proxy}
                  onChange={(e) => patchSso({ trust_proxy: e.target.checked })} />
                <span>Trust reverse proxy headers</span>
              </label>
            </div>
            {sso.disable_password_login && (
              <div className="field-hint" style={{ color: "var(--warn)", marginBottom: 10 }}>
                Test SSO sign-in in a private window before enabling this. You can recover anytime by setting{" "}
                <span className="mono">disable_password_login: false</span> in <span className="mono">config.yaml</span> and reloading.
              </div>
            )}
            <div className="form-grid">
              <div className="field">
                <label htmlFor="sso-provider">provider name</label>
                <input id="sso-provider" value={sso.provider_name} placeholder="Pocket ID"
                  onChange={(e) => patchSso({ provider_name: e.target.value })} />
                <div className="field-hint">shown on the login button (e.g. Pocket ID, Authentik)</div>
              </div>
              <div className="field">
                <label htmlFor="sso-issuer">issuer URL</label>
                <div className="row" style={{ gap: 6 }}>
                  <input id="sso-issuer" className="mono" style={{ flex: 1 }} value={sso.issuer_url}
                    placeholder="https://id.example.com"
                    onChange={(e) => {
                      ssoTestSeq.current++;
                      setSsoTesting(false);
                      setSsoTestRes(null);
                      setSsoTestErr("");
                      patchSso({ issuer_url: e.target.value });
                    }} />
                  <button className="btn" type="button" disabled={ssoTesting || !sso.issuer_url.trim()}
                    onClick={testSsoDiscovery}>
                    {ssoTesting ? "testing…" : "Test discovery"}
                  </button>
                </div>
                {ssoTestRes && (
                  <div className="field-hint" style={{ color: "var(--ok)" }}>
                    discovered {ssoTestRes.issuer} (auth: {ssoTestRes.authorization_endpoint})
                  </div>
                )}
                {ssoTestErr && <div className="field-err">{ssoTestErr}</div>}
              </div>
              <div className="field">
                <label htmlFor="sso-client-id">client ID</label>
                <input id="sso-client-id" className="mono" value={sso.client_id} placeholder="pocket-id-client-id"
                  onChange={(e) => patchSso({ client_id: e.target.value })} />
              </div>
              <div className="field">
                <label htmlFor="sso-client-secret">client secret</label>
                <input id="sso-client-secret" type="password" autoComplete="new-password" className="mono" value={sso.client_secret}
                  placeholder={secretPlaceholder}
                  onChange={(e) => patchSso({ client_secret: e.target.value, clear_client_secret: false })} />
                {cfg.sso?.client_secret_from_env && (
                  <div className="field-hint">
                    currently loaded from <span className="mono">YARDMASTER_SSO_CLIENT_SECRET</span>; entering a secret here overrides it in <span className="mono">config.yaml</span>.
                  </div>
                )}
                {cfg.sso?.has_client_secret && !cfg.sso.client_secret_from_env && (
                  <label className="checkbox" style={{ marginTop: 4, fontSize: 12 }}>
                    <input type="checkbox" checked={sso.clear_client_secret}
                      onChange={(e) => patchSso({ clear_client_secret: e.target.checked, ...(e.target.checked ? { client_secret: "" } : {}) })} />
                    <span>Clear saved client secret (switch to public PKCE client)</span>
                  </label>
                )}
              </div>
              <div className="field">
                <label htmlFor="sso-redirect-url">redirect URL override</label>
                <input id="sso-redirect-url" className="mono" value={sso.redirect_url}
                  placeholder="auto-detected from request host"
                  onChange={(e) => patchSso({ redirect_url: e.target.value })} />
                <div className="sso-callback-row" style={{ marginTop: 4 }}>
                  <span className="faint">Callback URL:</span>
                  <code className="mono">{callbackHint}</code>
                  <button className="btn" type="button" style={{ padding: "2px 8px", fontSize: 12 }}
                    onClick={() => copyText(callbackHint).then(() => toast("callback URL copied")).catch(() => toast("could not copy callback URL", "err"))}>
                    Copy
                  </button>
                </div>
              </div>
              <div className="field">
                <label htmlFor="sso-logout-url">logout URL (optional)</label>
                <input id="sso-logout-url" className="mono" value={sso.logout_url}
                  placeholder="https://id.example.com/logout"
                  onChange={(e) => patchSso({ logout_url: e.target.value })} />
                <div className="field-hint">optional IdP end-session URL to redirect to on Sign out</div>
              </div>
              <div className="field">
                <label htmlFor="sso-allowed-emails">allowed emails</label>
                <input id="sso-allowed-emails" className="mono" value={sso.allowed_emails}
                  placeholder="alice@example.com, bob@example.com"
                  onChange={(e) => patchSso({ allowed_emails: e.target.value })} />
                <div className="field-hint">comma-separated; leave both emails and groups empty to allow all IdP-permitted users</div>
              </div>
              <div className="field">
                <label htmlFor="sso-allowed-groups">allowed groups</label>
                <input id="sso-allowed-groups" className="mono" value={sso.allowed_groups}
                  placeholder="admins, infra"
                  onChange={(e) => patchSso({ allowed_groups: e.target.value })} />
                <div className="field-hint">matches the groups claim below (OR with allowed emails)</div>
              </div>
              <div className="field">
                <label htmlFor="sso-groups-claim">groups claim</label>
                <input id="sso-groups-claim" className="mono" value={sso.groups_claim} placeholder="groups"
                  onChange={(e) => patchSso({ groups_claim: e.target.value })} />
              </div>
              <div className="field">
                <label htmlFor="sso-scopes">scopes</label>
                <input id="sso-scopes" className="mono" value={sso.scopes} placeholder="openid, email, profile"
                  onChange={(e) => patchSso({ scopes: e.target.value })} />
              </div>
            </div>
            <div className="row" style={{ marginTop: 10 }}>
              <button className="btn primary" onClick={saveSso} disabled={busy || !ssoDirty()}>
                {busy ? "saving…" : "Save SSO"}
              </button>
            </div>
          </div>

          <div className="card" style={{ marginBottom: 16 }}>
            <h3>Routes</h3>
            <div className="faint" style={{ marginBottom: 8 }}>
              first match wins; the chain is tried in order. strategy <span className="mono">inherit</span> uses the
              global default above; <span className="mono">weighted-rr</span> spreads requests across chain providers
              by weights (the rest stay as fallbacks).
            </div>
            {routes && routes.length > 0 && (
              <table className="table">
                <thead>
                  <tr><th>match</th><th>chain</th><th>strategy</th><th>weights</th><th></th></tr>
                </thead>
                <tbody>
                  {routes.map((r, i) => (
                    <tr key={i}>
                      <td>
                        <input className="mono" aria-label={`match for route ${i + 1}`} value={r.match} style={{ width: 110 }}
                          placeholder="model-*" onChange={(e) => setRoute(i, { match: e.target.value })} />
                      </td>
                      <td>
                        <input className="mono" aria-label={`chain for ${r.match || `route ${i + 1}`}`} value={r.chain} style={{ width: "100%" }}
                          placeholder="provider-a, provider-b" onChange={(e) => setRoute(i, { chain: e.target.value })} />
                      </td>
                      <td>
                        <select aria-label={`strategy for ${r.match || `route ${i + 1}`}`} value={r.strategy}
                          onChange={(e) => setRoute(i, { strategy: e.target.value })}>
                          <option value="">inherit ({gStrategy === "weighted-rr" ? "weighted-rr" : "priority"})</option>
                          <option value="priority">priority</option>
                          <option value="weighted-rr">weighted-rr</option>
                        </select>
                      </td>
                      <td>
                        {effWeighted(r) ? (
                          <input className="mono" aria-label={`weights for ${r.match || `route ${i + 1}`}`} value={r.weights} style={{ width: 90 }}
                            placeholder="3, 1" onChange={(e) => setRoute(i, { weights: e.target.value })} />
                        ) : <span className="faint">—</span>}
                      </td>
                      <td>
                        <button className="icon-btn" aria-label={`remove route ${r.match || i + 1}`} title="remove route"
                          onClick={() => setRoutes((rs) => rs && rs.filter((_, j) => j !== i))}><IconX size={14} /></button>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
            {(!routes || routes.length === 0) && <div className="faint">no routes — requests resolve by provider model lists</div>}
            <div className="row" style={{ marginTop: 10 }}>
              <button className="btn" onClick={() => setRoutes((rs) => [...(rs ?? []), { match: "", chain: "", strategy: "", weights: "" }])}>
                + add route
              </button>
              <button className="btn primary" onClick={saveRoutes} disabled={busy || !routesDirty()}>
                {busy ? "saving…" : "Save routes"}
              </button>
            </div>
          </div>

          <div className="card">
            <div className="row wrap" style={{ marginBottom: 8 }}>
              <span><span className="muted">listen:</span> {cfg.listen}</span>
              <span><span className="muted">db:</span> {cfg.db_path}</span>
              <span><span className="muted">providers:</span> {cfg.providers?.length ?? 0}</span>
              <span className="spacer" />
              <button className="btn primary" onClick={reload} disabled={busy}>{busy ? "reloading…" : "Reload config"}</button>
              {msg && <span className={`badge ${msgErr ? "danger" : "ok"}`}>{msg}</span>}
            </div>
            <pre className="mono config-pre">{JSON.stringify(cfg, null, 2)}</pre>
            <div className="faint">keys are redacted. edit config.yaml on disk, then Reload. SIGHUP also reloads. dashboard edits (keys, providers, routes) rewrite config.yaml — comments in it are not preserved.</div>
          </div>
        </>
      )}
    </>
  );
}
