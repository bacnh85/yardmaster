const j = async (r: Response) => {
  if (r.status === 401) {
    window.dispatchEvent(new CustomEvent("auth:unauthorized"));
    throw new Error("unauthorized");
  }
  if (!r.ok) throw new Error((await r.text()) || `http ${r.status}`);
  return r.json();
};

const send = (method: string) => (path: string, body?: unknown, signal?: AbortSignal) =>
  fetch(`/admin/api/${path}`, {
    method,
    headers: {
      "X-Yardmaster-CSRF": "1",
      ...(body === undefined ? {} : { "Content-Type": "application/json" }),
    },
    body: body === undefined ? undefined : JSON.stringify(body),
    ...(signal ? { signal } : {}),
  }).then(j);

export const post = send("POST");
export const put = send("PUT");
export const del = send("DELETE");

export async function login(password: string) {
  const r = await fetch("/admin/api/login", {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-Yardmaster-CSRF": "1" },
    body: JSON.stringify({ password }),
  });
  if (r.status === 429) throw new Error("too many failed login attempts — try again later");
  if (r.status === 403) throw new Error("password login is disabled");
  if (r.status === 401) throw new Error("wrong password");
  if (!r.ok) throw new Error((await r.text()) || `http ${r.status}`);
  return r.json();
}

export const get = (path: string, signal?: AbortSignal) =>
  fetch(`/admin/api/${path}`, signal ? { signal } : undefined).then(j);

export interface AuthUser {
  name: string;
  email: string;
}

export interface AuthStatus {
  authenticated: boolean;
  auth_type?: string;
  user?: AuthUser;
  password_enabled: boolean;
  sso_enabled: boolean;
  sso_provider_name: string;
  sso_auto_redirect: boolean;
}

export interface SSOConfigView {
  enabled: boolean;
  provider_name: string;
  issuer_url: string;
  client_id: string;
  has_client_secret: boolean;
  client_secret_from_env: boolean;
  redirect_url: string;
  callback_url: string;
  scopes: string[];
  allowed_emails: string[];
  allowed_groups: string[];
  groups_claim: string;
  disable_password_login: boolean;
  auto_redirect: boolean;
  trust_proxy: boolean;
  logout_url: string;
}

export interface SSODiscoveryResult {
  ok: boolean;
  issuer: string;
  authorization_endpoint: string;
  token_endpoint: string;
  jwks_uri: string;
  userinfo_endpoint?: string;
  end_session_endpoint?: string;
}

export async function authStatus(): Promise<AuthStatus> {
  const r = await fetch("/admin/auth/status");
  if (!r.ok) throw new Error((await r.text()) || `http ${r.status}`);
  return r.json();
}

export async function logout(): Promise<{ ok: boolean; logout_url?: string }> {
  const r = await fetch("/admin/api/logout", {
    method: "POST",
    headers: { "X-Yardmaster-CSRF": "1" },
  });
  if (!r.ok) throw new Error((await r.text()) || `http ${r.status}`);
  return r.json();
}

export interface Summary {
  requests: number; errors: number; tok_in: number; tok_out: number;
  cache_read: number; cache_write: number; cached_requests?: number;
  cache_saved_usd?: number; cost_usd: number;
  ttft_p50_ms: number | null; ttft_p95_ms: number | null; avg_dur_ms: number;
  series: { ts: number; requests: number; errors: number; tok_in: number; tok_out: number; cache_read?: number; cost: number }[];
}
export interface ReqRow {
  id: number; ts: number; key: string; model: string; provider: string;
  status: number; stream: boolean; ttft_ms: number; dur_ms: number;
  tok_in: number; tok_out: number; cache_read: number; cache_write: number;
  cost_usd: number; err: string; attempts: number;
  queue_ms?: number; // absent from older servers → undefined → "–"
}
export interface BreakdownRow {
  name: string; requests: number; errors: number; tok_in: number; tok_out: number;
  cache_read: number; cache_write?: number; cached_requests?: number; cost: number; ttft_p50_ms: number | null;
}
export interface ModelSeriesPoint { ts: number; model: string; tok_in: number; tok_out: number; cost: number }
export interface KeyRow {
  name: string; key_suffix: string; allow: string[]; rpm: number; usage?: boolean | null;
  id?: string; // 32-hex derived reference handle (absent from older servers)
  created_at?: number; // unix ms; 0/undefined = legacy key, unknown
  last_used?: number; // unix ms; 0/undefined = never used
  monthly_usd?: number; // monthly spend cap; 0/undefined = unlimited (absent from older servers)
  month_spent?: number; // month-to-date spend (absent from older servers)
  month_limit_pct?: number; // spent/cap*100, only present when capped (absent from older servers)
}
export interface ProviderRow {
  name: string; wire: string; base_url: string; models: string[];
  prefix?: string; // absent from older servers → prefill degrades to ""
  session?: string; // absent from older servers → prefill degrades to ""
  rotation?: string; // absent from older servers → "first"
  subscription?: string; // absent from older servers → "" (no plan tier)
  preset: string; disabled: boolean;
  dispatch_interval_ms: number; auth_type: string;
  dispatch_burst?: number; // absent from older servers → 0 (= strict spacing)
  adaptive_thinking: boolean; inject_cache_control: boolean;
  zcode_signing?: boolean; // absent from older servers → prefill degrades to false
  start_plan?: boolean; // absent from older servers → prefill degrades to false
  extra_headers?: Record<string, string> | null;
  body_overrides?: Record<string, unknown> | null;
  proxy_url?: string;
  body_overrides_mode?: string;
  headers_timeout_s?: number;
  skip_when_exhausted?: boolean;
  connections: { label: string; suffix: string; disabled?: boolean }[];
  accounts: { name: string; kind: string; disabled: boolean; expires_at: number; state?: string; last_error?: string }[];
}
export interface RouteRow {
  match: string; chain: string[];
  strategy?: string; // "priority" (default) | "weighted-rr"
  weights?: number[]; // weighted-rr only, index-aligned with chain
}
export interface ComboMemberRow {
  provider: string;
  model?: string; // upstream id at that provider; absent = combo's model
  keys?: string[]; // key labels / account names; absent = all connections
  weight?: number; // weighted-rr only
}
export interface ComboRow {
  name: string;
  model?: string; // optional natural id; absent = per-member models (required per member)
  type?: string; // "chat" (default) | "decision" — decision = classifier members only
  strategy?: string; // inherit if empty | "priority" | "weighted-rr" | "adaptive" (chat only)
  members: ComboMemberRow[];
}
export interface ComboUsageRow {
  combo: string; provider: string;
  requests: number; errors: number;
  tok_in: number; tok_out: number; cache_read: number; cost: number;
  failovers: number; avg_attempts: number; ttft_p50_ms?: number | null;
}
export interface CooldownRow { provider: string; key: string; until: string }
export interface CatalogProvider {
  name: string; wire: string; prefix?: string; exposed: boolean;
  served_as: string; // routable id on this provider: "prefix/model" or bare
  input: number; output: number; cache_read: number; // this provider's own $/Mtok
  context?: number; max_output?: number; // this provider's own limits (0/absent = unknown)
}
export interface CatalogModel {
  id: string; name?: string; family: string; context?: number; max_output?: number;
  input: number; output: number; cache_read: number; cache_write: number;
  reasoning?: boolean; tool_call?: boolean; image?: boolean; free?: boolean;
  manual?: boolean; // curated by hand: not in the provider's catalog (no metadata)
  providers?: CatalogProvider[];
  combos?: string[]; // combo/<name> ids pooling this model
}
export interface ProbeResult {
  text: string; tok_in: number; tok_out: number;
  cost_usd: number; ttft_ms: number; dur_ms: number;
}
export interface LivePayload {
  active: { id: string; model: string; provider: string; key: string; stream: boolean; start: number; ttft_ms: number }[];
  inflight: number; total: number;
}

export interface KeyCreated { ok: boolean; key: string }

export const fmtN = (n: number | null | undefined) =>
  n == null ? "–" : n.toLocaleString("en-US", { maximumFractionDigits: 0 });
export const fmtUSD = (n: number, currency?: string) => {
  const sym = currency === "CNY" ? "¥" : "$";
  return n === 0 ? sym + "0" : n < 0.01 ? "<" + sym + "0.01" : sym + n.toFixed(2);
};
export const fmtMs = (n: number | null | undefined) =>
  n == null ? "–" : n >= 1000 ? `${(n / 1000).toFixed(1)}s` : `${Math.round(n)}ms`; // seconds ≥1s: mixed units on adjacent cards read worse
/** Catalog price per 1M tokens: -1 = unknown, 0 = free. Rounded to 3 decimals —
 *  upstream catalog floats carry noise (0.09999999999999999, 10.534600000000001). */
export const fmtPrice = (n: number) => (n < 0 ? "—" : n === 0 ? "free" : `$${Number(n.toFixed(3))}`);
export const fmtTok = (n: number) =>
  n >= 1_000_000 ? `${(n / 1_000_000).toFixed(n % 1_000_000 === 0 ? 0 : 1)}M`
  : n >= 1_000 ? `${(n / 1_000).toFixed(n % 1_000 === 0 ? 0 : 1)}K`
  : String(n);
export const fmtTime = (ts: number) => new Date(ts).toLocaleTimeString();
export const fmtDur = (ms: number) =>
  ms < 1000 ? `${Math.round(ms)}ms` : `${(ms / 1000).toFixed(1)}s`;

/** Generation tok/s — tokens out ÷ (duration − TTFT), the ZCode desktop
 *  convention. Wall-clock rates fold the multi-second server-side first-token
 *  wait into the divisor and read several times lower on short generations;
 *  this is the decode-phase rate agents actually experience after the first
 *  token. Null when degenerate (no output, non-stream, dur ≤ ttft). */
export const genTps = (r: Pick<ReqRow, "tok_out" | "dur_ms" | "ttft_ms">) => {
  const gen = r.dur_ms - r.ttft_ms;
  if (r.tok_out <= 0 || gen <= 0) return null;
  return r.tok_out / (gen / 1000);
};

/** Countdown label for an epoch-ms reset timestamp: "3h 57m", "4d", "—". */
export const fmtResetIn = (resetAtMs: number | null | undefined) => {
  if (!resetAtMs) return "—";
  const m = Math.round((resetAtMs - Date.now()) / 60000);
  if (m <= 0) return "—";
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60), rm = m % 60;
  if (h < 24) return rm ? `${h}h ${rm}m` : `${h}h`;
  const d = Math.floor(h / 24), rh = h % 24;
  return rh ? `${d}d ${rh}h` : `${d}d`;
};

export interface QuotaWindow { used: number; cap: number; unit?: string; exceeded?: boolean; reset_at?: number }
export interface QuotaAccount {
  label: string; suffix: string;
  five_hour?: QuotaWindow; weekly?: QuotaWindow;
  monthly?: QuotaWindow;
  monthly_credits?: number; monthly_total?: number; limited?: boolean; err?: string; currency?: string;
}
export interface QuotaGroup { source: string; providers: string[]; accounts: QuotaAccount[]; fetched_at: number }
