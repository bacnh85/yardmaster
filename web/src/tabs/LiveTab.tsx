import { useEffect, useState } from "react";
import { authStatus, get, fmtDur, fmtMs, fmtN, LivePayload } from "../api";
import { useTick } from "../hooks";
import { Empty, PageHead } from "../components";

const isShotMode = () => {
  const hash = location.hash;
  if (!hash) return false;
  const qIdx = hash.indexOf("?");
  const raw = qIdx >= 0 ? hash.slice(qIdx + 1) : hash.replace(/^#\/?/, "");
  return Boolean(new URLSearchParams(raw).get("shot"));
};

const SHOT = isShotMode(); // read once: pw flow clears the hash

export function LiveTab() {
  const [live, setLive] = useState<LivePayload | null>(null);
  const [connected, setConnected] = useState(false);
  const [everConnected, setEverConnected] = useState(false);
  const [slowStart, setSlowStart] = useState(false);
  useTick(1000, Boolean(live && live.active.length > 0)); // keep elapsed cells ticking only when active requests exist

  useEffect(() => {
    // shot=1: single snapshot via fetch (for headless captures) instead of SSE
    if (SHOT) {
      const ctrl = new AbortController();
      get("summary?hours=1", ctrl.signal)
        .then((s: { inflight: number; total: number }) => {
          setLive({ active: [], inflight: s.inflight, total: s.total });
          setConnected(true);
          setEverConnected(true);
        })
        .catch((e: unknown) => {
          if (typeof e === "object" && e !== null && (e as { name?: string }).name === "AbortError") return;
          setConnected(false);
        });
      return () => ctrl.abort();
    }
    let active = true;
    let probingAuth = false;
    const es = new EventSource("/admin/api/live");
    es.onopen = () => { setConnected(true); setEverConnected(true); };
    es.onmessage = (m) => {
      try { setLive(JSON.parse(m.data)); } catch { /* partial frame — wait for the next one */ }
    };
    es.onerror = () => {
      setConnected(false);
      if (probingAuth) return;
      probingAuth = true;
      authStatus()
        .then((s) => {
          if (!active) return;
          if (!s.authenticated) {
            es.close();
            window.dispatchEvent(new CustomEvent("auth:unauthorized"));
          }
        })
        .catch(() => {})
        .finally(() => { probingAuth = false; });
    };
    return () => { active = false; es.close(); };
  }, []);
  // "connecting…" only after a grace period — fast loads must never see a banner
  useEffect(() => {
    if (everConnected) return;
    const t = setTimeout(() => setSlowStart(true), 2500);
    return () => clearTimeout(t);
  }, [everConnected]);

  return (
    <>
      <PageHead title="Live" desc="Requests currently streaming through the proxy" />
      {!connected && everConnected && (
        <div className="reconnecting banner" role="status">connection lost — reconnecting…</div>
      )}
      {!connected && !everConnected && slowStart && (
        <div className="reconnecting banner" role="status">connecting…</div>
      )}
      {!live && connected && <Empty>waiting for data…</Empty>}
      {live && (
        <>
          <div className="card live-head">
            <span className={`livedot ${live.inflight > 0 ? "on" : ""}`} aria-hidden />
            <span className="value num">{fmtN(live.inflight)}</span>
            <span className="muted">in flight</span>
            <span className="spacer" />
            <span className="faint">{fmtN(live.total)} requests since start</span>
          </div>
          <div className="card" style={{ padding: 0 }}>
            <h3 className="card-pad">In flight</h3>
            {live.active.length === 0 ? (
              <Empty>no active requests</Empty>
            ) : (
              <div className="table-wrap">
                <table>
                  <thead><tr>
                    <th>model</th><th>provider</th><th>key</th>
                    <th className="n">ttft</th><th className="n">elapsed</th>
                  </tr></thead>
                  <tbody>
                    {live.active.map((a) => (
                      <tr key={a.id}>
                        <td>{a.model}</td>
                        <td>{a.provider}</td>
                        <td>{a.key}</td>
                        <td className="n">{a.ttft_ms > 0 ? fmtMs(a.ttft_ms) : "…"}</td>
                        <td className="n">{fmtDur(Math.max(0, Date.now() - a.start))}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        </>
      )}
    </>
  );
}
