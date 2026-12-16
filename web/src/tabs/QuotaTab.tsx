import { useState } from "react";
import { get, fmtResetIn, fmtTok, fmtUSD, type QuotaAccount, type QuotaGroup, type QuotaWindow } from "../api";
import { useApi, usePoll } from "../hooks";
import { Empty, ErrorBanner, PageHead, toast } from "../components";

/** Percent used of a usage window (0 when absent/uncapped). */
export const pct = (w?: QuotaWindow) => (!w || w.cap <= 0 ? 0 : Math.min(100, Math.round((w.used / w.cap) * 100)));

/** Server suffix() already carries its leading ellipsis ("…nh.com") — never
 *  prefix another, or every row renders "……". Tolerates a suffix without one
 *  so an older server build still reads correctly. */
export const ellipsis = (s: string) => (s.startsWith("…") ? s : `…${s}`);

/** Monthly allowance as a bar-ready window: cap = plan total (identified from
 *  the account's window caps), used = total − remaining. Undefined when the
 *  plan total is unknown. Monthly resets on the account's billing-cycle date,
 *  which the provider API does not expose. */
export const monthlyWindow = (a: QuotaAccount): QuotaWindow | undefined =>
  a.monthly_total && a.monthly_credits != null && a.monthly_total > 0
    ? { used: Math.max(0, a.monthly_total - a.monthly_credits), cap: a.monthly_total }
    : undefined;

const SOURCE_LABEL: Record<string, string> = { commandcode: "Command Code", deepseek: "DeepSeek", zai: "Z.AI GLM Coding Plan", opencode: "OpenCode Go", openrouter: "OpenRouter", ollama: "Ollama Cloud", codex: "OpenAI Codex (ChatGPT plan)" };

/** Client mirror of the server matcher (internal/server/quota.go quotaSource).
 *  host (not hostname) keeps the port in play, matching Go's url.Host compare. */
export const isQuotaProvider = (base_url: string) => {
  try {
    const h = new URL(base_url).host.toLowerCase();
    const p = new URL(base_url).pathname.toLowerCase();
    return h === "api.commandcode.ai" || h === "api.deepseek.com" || h === "api.z.ai" || h === "zcode.z.ai"
      || (h === "opencode.ai" && p.includes("/go/")) // zen/go/v1 = Go subscription; plain zen/v1 has no usage API
      || h === "openrouter.ai" || h === "ollama.com"
      || h === "chatgpt.com"; // plan windows; api.openai.com keys have no usage API
  } catch { return false; }
};

function Bar({ p }: { p: number }) {
  const tone = p >= 95 ? "danger" : p >= 80 ? "warn" : "";
  return (
    <div className="quota-bar" role="img" aria-label={`${p}% used`}>
      <div className={`quota-fill ${tone}`} style={{ width: `${p}%` }} />
    </div>
  );
}

/** One usage window cell: bar + $used/$cap (or % for credit windows, or raw
 *  grant units for start-plan credits) + reset countdown. */
const WindowCell = ({ w }: { w?: QuotaWindow }) => {
  if (!w) return <span className="faint">—</span>;
  const value = w.unit === "pct" ? `${Math.round(w.used)}%`
    : w.unit === "units" ? <>{fmtTok(w.used)} / {fmtTok(w.cap)}</>
    : <>{fmtUSD(w.used)} / {fmtUSD(w.cap)}</>;
  return (
    <div className="quota-cell">
      <Bar p={pct(w)} />
      <span className="quota-meta">
        <span className="num">{value}</span>
        {w.reset_at ? <span className="faint">{w.unit === "units" ? "expires" : "resets"} in {fmtResetIn(w.reset_at)}</span> : null}
      </span>
    </div>
  );
};

/** Accounts table for one quota group — shared by the Quota tab and the
 *  Command Code provider detail page. The masked key suffix is hover-tooltip
 *  plus sr-only text; labels duplicated within the group also show it visibly
 *  (touch has no tooltips — duplicates must stay distinguishable). */
export function QuotaTable({ accounts }: { accounts: QuotaAccount[] }) {
  const dupLabels = new Set(
    accounts.filter((a, i) => accounts.some((b, j) => i !== j && b.label === a.label)).map((a) => a.label),
  );
  return (
    <div className="table-wrap">
      <table className="quota-t">
        <thead><tr>
          <th>account</th>
          <th>5-hour</th>
          <th>weekly</th>
          <th>monthly</th>
        </tr></thead>
        <tbody>
          {accounts.map((a, i) => (
            <tr key={`${i}-${a.label}-${a.suffix}`}>
              <td>
                {/* codex rows are OAuth accounts, not API keys — the suffix is the account name */}
                <span title={`${a.label} ${ellipsis(a.suffix)}`}>
                  {a.label}
                  {dupLabels.has(a.label) && <span className="mono faint"> {ellipsis(a.suffix)}</span>}
                  <span className="sr-only"> {ellipsis(a.suffix)}</span>
                </span>
                {a.limited && <span className="badge warn" title="provider reports this account as rate-limited">limited</span>}
                {a.err && <div className="field-err">{a.err}</div>}
              </td>
              <td><WindowCell w={a.five_hour} /></td>
              <td><WindowCell w={a.weekly} /></td>
              <td title={a.monthly ? "monthly usage window" : "monthly allowance or prepaid balance · reset date not exposed by the provider API"}>
                {a.monthly
                  ? <WindowCell w={a.monthly} />
                  : monthlyWindow(a)
                    ? <WindowCell w={monthlyWindow(a)} />
                    : a.monthly_credits != null
                      ? <span className="quota-cell"><span className="num">{fmtUSD(a.monthly_credits, a.currency)} <span className="faint">left</span></span></span>
                      : <span className="faint">—</span>}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

export function QuotaTab() {
  const { data, error, loading, reload } = useApi<{ quotas: QuotaGroup[] }>("quota");
  usePoll(reload, 30000);
  const [refreshing, setRefreshing] = useState(false);
  const quotas = data?.quotas ?? [];
  const refreshNow = async () => {
    setRefreshing(true);
    try {
      await get("quota?refresh=1");
      reload();
    } catch (e: unknown) {
      toast(String(e instanceof Error ? e.message : e) || "quota refresh failed", "err");
    } finally {
      setRefreshing(false);
    }
  };
  return (
    <>
      <PageHead title="Quota" desc="Provider subscription usage windows per account">
        <button className="btn sm" title="bypass the 60s server cache" disabled={refreshing}
          onClick={refreshNow}>{refreshing ? "refreshing…" : "refresh"}</button>
      </PageHead>
      {error && <ErrorBanner msg={error} onRetry={reload} />}
      {loading && quotas.length === 0 && <div className="faint" style={{ padding: 8 }}>loading…</div>}
      {!loading && quotas.length === 0 && !error && (
        <Empty>no providers expose usage yet — connect Command Code, DeepSeek, Z.AI, OpenCode Go or an OpenAI Codex subscription under Providers</Empty>
      )}
      {quotas.map((g) => (
        <div className="card" key={g.source} style={{ marginBottom: 16 }}>
          <div className="row spread baseline">
            <h3>{SOURCE_LABEL[g.source] ?? g.source}</h3>
            <span className="faint" title="usage is cached for 60s">fetched {new Date(g.fetched_at).toLocaleTimeString()}</span>
          </div>
          <QuotaTable accounts={g.accounts} />
        </div>
      ))}
    </>
  );
}
