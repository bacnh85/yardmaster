import { useEffect, useRef, useState } from "react";
import { authStatus, get, login, logout, type AuthStatus } from "./api";
import { ErrorBoundary, Toaster } from "./components";
import { TABS, tabFromHash, providerDetailFromHash, type Tab } from "./route";
import {
  IconActivity, IconChart, IconCache, IconGauge, IconLayers, IconList, IconKey, IconServer, IconSettings,
  IconShield, IconSun, IconMoon, IconShuffle, IconLogOut,
} from "./icons";
import { LiveTab } from "./tabs/LiveTab";
import { CombosTab } from "./tabs/CombosTab";
import { UsageTab } from "./tabs/UsageTab";
import { CacheTab } from "./tabs/CacheTab";
import { QuotaTab } from "./tabs/QuotaTab";
import { LatencyTab } from "./tabs/LatencyTab";
import { RequestsTab } from "./tabs/RequestsTab";
import { EndpointsTab } from "./tabs/EndpointsTab";
import { ModelsTab } from "./tabs/ModelsTab";
import { ProvidersTab } from "./tabs/ProvidersTab";
import { SettingsTab } from "./tabs/SettingsTab";

const NAV: { group: string; tabs: { id: Tab; label: string; icon: React.ReactNode }[] }[] = [
  {
    group: "Proxy", tabs: [
      { id: "live", label: "Live", icon: <IconActivity /> },
      { id: "usage", label: "Usage", icon: <IconChart /> },
      { id: "cache", label: "Cache", icon: <IconCache /> },
      { id: "quota", label: "Quota", icon: <IconShield /> },
      { id: "latency", label: "Latency", icon: <IconGauge /> },
      { id: "requests", label: "Requests", icon: <IconList /> },
    ],
  },
  {
    group: "Access", tabs: [
      { id: "endpoints", label: "Endpoints", icon: <IconKey /> },
      { id: "models", label: "Models", icon: <IconLayers /> },
      { id: "providers", label: "Providers", icon: <IconServer /> },
      { id: "combos", label: "Combos", icon: <IconShuffle /> },
    ],
  },
  { group: "System", tabs: [{ id: "settings", label: "Settings", icon: <IconSettings /> }] },
];

// #/tab in the hash keeps the tab across refresh/back; legacy #tab=... and #pw=... still honored
const tabFromLocation = (): Tab => tabFromHash(location.hash);

function isSafeHttpUrl(raw: string): boolean {
  try {
    const u = new URL(raw);
    return u.protocol === "http:" || u.protocol === "https:";
  } catch {
    return false;
  }
}

function consumePasswordHash(): string | null {
  const hash = location.hash;
  if (!hash) return null;
  const qIdx = hash.indexOf("?");
  if (qIdx >= 0) {
    const pathPart = hash.slice(0, qIdx);
    const params = new URLSearchParams(hash.slice(qIdx + 1));
    const pw = params.get("pw");
    if (pw === null) return null;
    params.delete("pw");
    const rest = params.toString();
    const nextHash = rest ? `${pathPart}?${rest}` : pathPart;
    history.replaceState(null, "", `${location.pathname}${location.search}${nextHash}`);
    return pw;
  }
  const raw = hash.replace(/^#\/?/, "");
  const params = new URLSearchParams(raw);
  const pw = params.get("pw");
  if (pw === null) return null;
  params.delete("pw");
  const rest = params.toString();
  const nextHash = rest ? `#${rest}` : "";
  history.replaceState(null, "", `${location.pathname}${location.search}${nextHash}`);
  return pw;
}

const DEFAULT_AUTH: AuthStatus = {
  authenticated: false,
  password_enabled: true,
  sso_enabled: false,
  sso_provider_name: "SSO",
  sso_auto_redirect: false,
};

const defaultNavigate = (url: string) => {
  window.location.assign(url);
};

export default function App() {
  const [auth, setAuth] = useState<AuthStatus | null>(null);
  const [tab, setTab] = useState<Tab>(tabFromLocation);
  const [providerDetail, setProviderDetail] = useState<string>(() => providerDetailFromHash(location.hash));
  const [theme, setTheme] = useState<string>(() => document.documentElement.dataset.theme || "light");
  const [version, setVersion] = useState("");

  const refreshAuth = async () => {
    try {
      const s = await authStatus();
      setAuth(s);
      return s;
    } catch {
      setAuth((prev) => ({ ...(prev ?? DEFAULT_AUTH), authenticated: false }));
      return null;
    }
  };

  // deep link: #pw=<password>&tab=<tab> (hash stays client-side; also enables
  // headless captures). pw is unconditionally stripped from the hash immediately
  // so it can never be forwarded into an SSO ?next= redirect parameter.
  useEffect(() => {
    let active = true;
    const pw = consumePasswordHash();
    const allowHashLogin =
      import.meta.env.DEV ||
      location.hostname === "127.0.0.1" ||
      location.hostname === "localhost" ||
      location.hostname === "[::1]";
    (async () => {
      const status = await authStatus().catch(() => DEFAULT_AUTH);
      if (!active) return;
      if (pw && allowHashLogin && !status.authenticated && status.password_enabled) {
        try {
          await login(pw);
          const after = await authStatus().catch(() => ({ ...status, authenticated: true }));
          if (active) setAuth(after);
          return;
        } catch {
          if (active) setAuth({ ...status, authenticated: false });
          return;
        }
      }
      setAuth(status);
    })();
    return () => { active = false; };
  }, []);

  // any 401 from an API call (poll, mutation, load) drops back to the login screen
  useEffect(() => {
    const on401 = () => {
      setAuth((prev) => ({ ...(prev ?? DEFAULT_AUTH), authenticated: false }));
      void refreshAuth();
    };
    window.addEventListener("auth:unauthorized", on401);
    return () => window.removeEventListener("auth:unauthorized", on401);
  }, []);

  // two-way tab <-> URL hash
  useEffect(() => {
    const onHash = () => {
      setTab(tabFromLocation());
      setProviderDetail(providerDetailFromHash(location.hash));
    };
    window.addEventListener("hashchange", onHash);
    return () => window.removeEventListener("hashchange", onHash);
  }, []);
  const selectTab = (t: Tab) => {
    setTab(t);
    setProviderDetail("");
    history.pushState(null, "", `#/${t}`);
  };
  const openProviderDetail = (id: string) => {
    setProviderDetail(id);
    history.pushState(null, "", `#/providers/${encodeURIComponent(id)}`);
  };
  const closeProviderDetail = () => {
    setProviderDetail("");
    history.pushState(null, "", "#/providers");
  };

  useEffect(() => {
    document.documentElement.dataset.theme = theme;
    const meta = document.querySelector('meta[name="theme-color"]');
    if (meta) meta.setAttribute("content", theme === "dark" ? "#1C1917" : "#115E59");
  }, [theme]);
  // persist on explicit toggle only — a theme= hash link (headless captures) boots
  // with its dataset theme but must not clobber the visitor's saved choice
  const toggleTheme = () => {
    const next = theme === "dark" ? "light" : "dark";
    setTheme(next);
    try { localStorage.setItem("ar-theme", next); } catch { /* private mode etc. — session theme still works */ }
  };
  useEffect(() => {
    if (!auth?.authenticated) return;
    get("version").then((v: { version: string }) => setVersion(v.version)).catch(() => {});
  }, [auth?.authenticated]);

  if (auth === null) return <div className="empty">loading…</div>;
  if (!auth.authenticated) return <Login auth={auth} onOk={() => void refreshAuth()} />;

  const userLabel = auth.auth_type === "oidc" ? (auth.user?.email || auth.user?.name || "") : "";
  const handleSignOut = async () => {
    try {
      const res = await logout();
      if (res.logout_url && isSafeHttpUrl(res.logout_url)) {
        defaultNavigate(res.logout_url);
        return;
      }
    } catch { /* fallback to logged-out screen even on transient error */ }
    defaultNavigate("/?logged_out=1");
  };

  return (
    <div className="shell">
      <a className="skip-link" href="#main-content">Skip to main content</a>
      <nav className="side" aria-label="main navigation">
        <div className="brand"><img src="/logo.png" alt="" width={20} height={20} />Yardmaster</div>
        {NAV.map((g) => (
          <div key={g.group} className="nav-group-wrap">
            <div className="nav-group">{g.group}</div>
            {g.tabs.map((t) => (
              <button type="button" key={t.id} aria-current={tab === t.id ? "page" : undefined} className="nav-item"
                aria-label={t.label}
                onClick={() => selectTab(t.id)}>
                {t.icon}<span>{t.label}</span>
              </button>
            ))}
          </div>
        ))}
        <div className="side-bottom">
          {userLabel && <div className="side-user" title={userLabel}>{userLabel}</div>}
          <div className="side-foot">
            <button type="button" className="icon-btn" aria-label="toggle theme" title="toggle theme"
              onClick={toggleTheme}>
              {theme === "dark" ? <IconSun /> : <IconMoon />}
            </button>
            <div className="ver faint">{version ? `v${version}` : ""}</div>
            {auth.auth_type !== "anon" && auth.auth_type !== "basic" && (
              <button type="button" className="icon-btn" aria-label="sign out" title="sign out" onClick={handleSignOut}>
                <IconLogOut size={15} />
              </button>
            )}
          </div>
        </div>
      </nav>
      <main id="main-content" tabIndex={-1}>
        <ErrorBoundary resetKey={`${tab}:${providerDetail}`}>
          {tab === "live" && <LiveTab />}
          {tab === "usage" && <UsageTab />}
          {tab === "cache" && <CacheTab />}
          {tab === "quota" && <QuotaTab />}
          {tab === "latency" && <LatencyTab />}
          {tab === "requests" && <RequestsTab />}
          {tab === "endpoints" && <EndpointsTab />}
          {tab === "models" && <ModelsTab />}
          {tab === "providers" && (
            <ProvidersTab detail={providerDetail} onOpenDetail={openProviderDetail} onCloseDetail={closeProviderDetail} />
          )}
          {tab === "combos" && <CombosTab />}
          {tab === "settings" && <SettingsTab />}
        </ErrorBoundary>
      </main>
      <Toaster />
    </div>
  );
}

function authErrorMessage(code: string | null): string {
  switch (code) {
    case "access_denied":
      return "Sign-in was cancelled at the identity provider.";
    case "invalid_request":
      return "Identity provider rejected the request (invalid_request) — check your Callback URL, PKCE, and client settings in the IdP, or check Yardmaster logs.";
    case "unauthorized":
      return "Your account is not authorized to access Yardmaster.";
    case "invalid_state":
      return "Login session expired or state mismatch — please try again.";
    case "oidc_error":
      return "Single Sign-On failed — check your OIDC provider configuration.";
    default:
      return code ? `Single Sign-On failed (${code}).` : "";
  }
}

export function Login({
  auth,
  onOk,
  navigateTo = defaultNavigate,
}: {
  auth: AuthStatus;
  onOk: () => void | Promise<unknown>;
  navigateTo?: (url: string) => void;
}) {
  const [pw, setPw] = useState("");
  const [err, setErr] = useState("");
  const [info, setInfo] = useState("");
  const [busy, setBusy] = useState(false);
  const redirected = useRef(false);
  const mounted = useRef(true);
  useEffect(() => () => { mounted.current = false; }, []);

  useEffect(() => {
    const params = new URLSearchParams(location.search);
    const authErr = params.get("auth_error");
    const loggedOut = params.get("logged_out") === "1";
    const forceLocal = params.get("local") === "1";

    if (authErr) setErr(authErrorMessage(authErr));
    if (loggedOut) setInfo("You have been signed out.");

    if (authErr || loggedOut || forceLocal) {
      // Mark handled before cleaning location.search so StrictMode double-effects
      // or subsequent auth refreshes cannot trigger an auto-redirect loop.
      redirected.current = true;
    }
    if (authErr || loggedOut) {
      params.delete("auth_error");
      params.delete("logged_out");
      const qs = params.toString();
      history.replaceState(null, "", location.pathname + (qs ? `?${qs}` : "") + location.hash);
    }

    const shouldAutoRedirect = auth.sso_enabled && (auth.sso_auto_redirect || !auth.password_enabled);
    if (shouldAutoRedirect && !authErr && !loggedOut && !forceLocal && !redirected.current) {
      redirected.current = true;
      const next = `${location.pathname}${location.hash}`;
      navigateTo(`/admin/auth/login?next=${encodeURIComponent(next)}`);
    }
  }, [auth.sso_enabled, auth.sso_auto_redirect, auth.password_enabled, navigateTo]);

  const startSSO = () => {
    const next = `${location.pathname}${location.hash}`;
    navigateTo(`/admin/auth/login?next=${encodeURIComponent(next)}`);
  };

  const providerLabel = auth.sso_provider_name || "SSO";

  return (
    <div className="login card">
      <h3>Yardmaster</h3>
      {info && <div className="login-info">{info}</div>}
      {err && <div className="error">{err}</div>}
      {auth.sso_enabled && (
        <button className="btn primary" type="button" onClick={startSSO}>
          Sign in with {providerLabel}
        </button>
      )}
      {auth.sso_enabled && auth.password_enabled && <div className="login-divider">or</div>}
      {auth.password_enabled && (
        <form style={{ display: "grid", gap: 12 }} onSubmit={(e) => {
          e.preventDefault();
          setBusy(true);
          setErr("");
          login(pw)
            .then(() => onOk())
            .catch((ex: unknown) => {
              if (!mounted.current) return;
              const msg = ex instanceof Error ? ex.message : "";
              setErr(msg || "wrong password");
            })
            .finally(() => {
              if (mounted.current) setBusy(false);
            });
        }}>
          <input type="password" placeholder="admin password" autoComplete="current-password" value={pw} autoFocus={!auth.sso_enabled}
            onChange={(e) => setPw(e.target.value)} />
          <button className={auth.sso_enabled ? "btn" : "btn primary"} type="submit" disabled={busy || !pw}>
            {busy ? "signing in…" : "Sign in"}
          </button>
        </form>
      )}
    </div>
  );
}
