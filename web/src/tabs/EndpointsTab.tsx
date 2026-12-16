import { useEffect, useState } from "react";
import { get, post, put, del, KeyCreated, KeyRow } from "../api";
import { useApi } from "../hooks";
import { Confirm, CopyBtn, Empty, ErrorBanner, Modal, PageHead, toast } from "../components";
import { IconPlus } from "../icons";
import { ModelPicker, type RoutableModel } from "../ModelPicker";

/** unix ms → local date-time; "—" for legacy keys (no timestamp recorded). */
const fmtWhen = (ms?: number) => (ms ? new Date(ms).toLocaleString() : "—");

/** Budget cell: "$spent / $cap"; "–" when the key has no monthly cap.
 *  Title carries the rounded spend-vs-cap percent (e.g. "42% of cap"). */
export const budgetCell = (k: KeyRow): { text: string; title?: string } => {
  if (!k.monthly_usd || k.monthly_usd <= 0) return { text: "–" };
  return {
    text: `$${(k.month_spent ?? 0).toFixed(2)} / $${k.monthly_usd.toFixed(2)}`,
    title: k.month_limit_pct != null ? `${Math.round(k.month_limit_pct)}% of cap` : undefined,
  };
};

const ENDPOINTS: [string, string, string][] = [
  ["POST", "/v1/chat/completions", "OpenAI wire (streaming supported)"],
  ["POST", "/v1/messages", "Anthropic wire (streaming supported)"],
  ["POST", "/v1/messages/count_tokens", "Anthropic token count"],
  ["POST", "/v1beta/models/{model}:generateContent", "Gemini-native wire (:streamGenerateContent?alt=sse streams; x-goog-api-key or Bearer auth)"],
  ["POST", "/v1/systemone", "System One decisions — {model, state, questions} in, typed answers out (/v1/classifier and /v1/decisions are aliases)"],
  ["GET", "/v1/systemone/models", "list decision models (prefixed ids) — discovery for System One clients (pi-classifier); /v1/models stays chat-only"],
  ["GET", "/v1/models", "models routable by your key"],
  ["GET", "/v1/usage", "upstream provider usage for your key (?provider=<prefix>)"],
  ["GET", "/healthz", "liveness (no auth)"],
];

export function EndpointsTab() {
  const { data, error, loading, reload } = useApi<{ keys: KeyRow[] }>("keys");
  const { data: cfg } = useApi<{ listen: string }>("config");
  const { data: routable } = useApi<{ models: RoutableModel[] }>("routable");
  const keys = data?.keys ?? [];
  const [name, setName] = useState("");
  const [allow, setAllow] = useState<string[]>([]); // [] = all models (server coerces to ["*"])
  const [allowUsage, setAllowUsage] = useState(true);
  const [created, setCreated] = useState<KeyCreated | null>(null);
  const [err, setErr] = useState("");
  const [revoking, setRevoking] = useState<KeyRow | null>(null);
  const [editing, setEditing] = useState<KeyRow | null>(null);
  const [showAdd, setShowAdd] = useState(false);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (!created) return;
    const t = setTimeout(() => setCreated(null), 120_000);
    return () => clearTimeout(t);
  }, [created]);

  // API base as reachable from THIS browser (origin — tunnel/proxy-safe).
  // When yardmaster binds an explicit host (e.g. 127.0.0.1:8787), that is also
  // shown as the machine-local URL; ":8787" binds all interfaces so origin
  // already points at the right machine.
  const base = location.origin;
  const listen = cfg?.listen ?? "";
  const local = /^(?:127\.0\.0\.1|localhost)/.test(listen) ? `http://${listen}` : "";

  const addKey = async (e: React.FormEvent) => {
    e.preventDefault();
    setErr("");
    setBusy(true);
    try {
      const createdName = name.trim();
      const r = (await post("keys", { name: createdName, allow, usage: allowUsage })) as KeyCreated;
      setCreated(r);
      setShowAdd(false);
      setName("");
      setAllow([]);
      reload();
      toast(`key "${createdName}" created`);
    } catch (e2) {
      setErr(String(e2 instanceof Error ? e2.message : e2));
    } finally {
      setBusy(false);
    }
  };

  const revoke = async (k: KeyRow) => {
    setRevoking(null);
    try {
      await del(`keys/${encodeURIComponent(k.name)}`);
      reload();
      toast(`key "${k.name}" revoked`);
    } catch (e2) {
      toast(String(e2), "err");
    }
  };

  const setUsage = async (k: KeyRow, usage: boolean) => {
    try {
      await put(`keys/${encodeURIComponent(k.name)}`, { usage });
      reload();
      toast(`usage ${usage ? "allowed" : "revoked"} for "${k.name}"`);
    } catch (e2) {
      toast(String(e2), "err");
    }
  };

  const saveEdit = async (k: KeyRow, d: KeyDraft) => {
    try {
      await put(`keys/${encodeURIComponent(k.name)}`, {
        name: d.name.trim(),
        allow: d.allow.length ? d.allow : ["*"],
        rpm: Number(d.rpm) || 0,
        usage: d.usage,
        ...(d.key.trim() ? { key: d.key.trim() } : {}), // blank = keep the secret
        ...(d.monthly.trim() !== "" ? { monthly_usd: Number(d.monthly) || 0 } : {}), // blank = keep stored cap; 0 = unlimited
      });
      setEditing(null);
      reload();
      toast(`key "${d.name.trim()}" saved${d.key.trim() ? " — secret rotated" : ""}`);
    } catch (e2) {
      toast(String(e2 instanceof Error ? e2.message : e2), "err");
    }
  };

  const closeAdd = () => { setShowAdd(false); setErr(""); };

  return (
    <>
      <PageHead title="Endpoints &amp; keys" desc="Point your agents here; issue and revoke dashboard API keys" />
      {error && <ErrorBanner msg={error} onRetry={reload} />}

      <div className="card">
        <h3>Inbound endpoints</h3>
        <div className="key-reveal" style={{ marginBottom: 12 }}>
          <span className="mono">{base}/v1</span>
          <CopyBtn text={base + "/v1"} what="base URL" />
          {local && (
            <span className="muted" style={{ marginLeft: 12 }}>
              local: <span className="mono">{local}/v1</span>
            </span>
          )}
        </div>
        <div className="table-wrap">
          <table>
            <thead><tr><th>method</th><th>path</th><th>notes</th></tr></thead>
            <tbody>
              {ENDPOINTS.map(([m, p, note]) => (
                <tr key={p}><td className="mono">{m}</td><td className="mono">{p}</td><td className="muted">{note}</td></tr>
              ))}
            </tbody>
          </table>
        </div>
        <div className="faint" style={{ marginTop: 8 }}>
          authenticate with <span className="mono">Authorization: Bearer &lt;key&gt;</span> or <span className="mono">x-api-key: &lt;key&gt;</span>
        </div>
      </div>

      <div className="card">
        <div className="row spread" style={{ marginBottom: 12 }}>
          <h3 style={{ margin: 0 }}>API keys</h3>
          <button className="btn primary" onClick={() => setShowAdd(true)}>
            <IconPlus size={14} /> Add API key
          </button>
        </div>
        {created && (
          <div className="key-reveal" style={{ marginBottom: 12 }}>
            <span>
              new key (shown once): <span className="mono">{created.key}</span>
            </span>
            <CopyBtn text={created.key} what="key" />
            <button type="button" className="btn sm" onClick={() => setCreated(null)}>Dismiss</button>
          </div>
        )}
        {loading && keys.length === 0 ? <div className="faint" style={{ padding: 12 }}>loading…</div>
          : keys.length === 0 ? <Empty>no keys configured</Empty> : (
            <div className="table-wrap" style={{ marginTop: 12 }}>
              <table>
                <thead><tr>
                  <th>name</th><th>API key ID</th><th>key</th>
                  <th>created</th><th>last used</th>
                  <th>allowed models</th><th className="n">rpm</th><th>budget</th><th>usage api</th><th />
                </tr></thead>
                <tbody>
                  {keys.map((k) => (
                    <tr key={k.name}>
                      <td>{k.name}</td>
                      <td className="mono" title="stable reference — sha256 of the key (first 16 bytes)">{k.id ?? "—"}</td>
                      <td className="mono">{k.key_suffix}</td>
                      <td className="faint">{fmtWhen(k.created_at)}</td>
                      <td className="faint">{fmtWhen(k.last_used)}</td>
                      <td className="mono">{k.allow.join(", ")}</td>
                      <td className="n">{k.rpm > 0 ? k.rpm.toLocaleString() : "–"}</td>
                      {(() => { const b = budgetCell(k); return (
                        <td className={b.title ? "n" : "n faint"} title={b.title}>{b.text}</td>
                      ); })()}
                      <td>
                        <select
                          value={k.usage === false ? "revoked" : "allowed"}
                          onChange={(e) => setUsage(k, e.target.value === "allowed")}
                          aria-label={`usage permission for ${k.name}`}
                        >
                          <option value="allowed">allowed</option>
                          <option value="revoked">revoked</option>
                        </select>
                      </td>
                      <td>
                        {/* flex goes on a div, never on the td: a flex td drops out of
                            table-cell layout (anonymous wrapper) and misaligns the row */}
                        <div className="row" style={{ gap: 6 }}>
                          <button className="btn sm" aria-label={`edit key ${k.name}`} onClick={() => setEditing(k)}>edit</button>
                          <button className="btn sm danger" aria-label={`revoke key ${k.name}`} onClick={() => setRevoking(k)}>revoke</button>
                        </div>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
      </div>

      {revoking && (
        <Confirm title={`Revoke key "${revoking.name}"?`} danger action="Revoke"
          body={<>Clients using this key stop working immediately.</>}
          onDone={(ok) => { if (ok) revoke(revoking); else setRevoking(null); }} />
      )}

      {showAdd && (
        <Modal title="Add API key" onClose={closeAdd}>
          <form onSubmit={addKey} style={{ display: "grid", gap: 12 }}>
            <div className="form-grid">
              <div className="field full">
                <label htmlFor="ak-name">name</label>
                <input id="ak-name" placeholder="e.g. pi-tui" value={name} required autoFocus
                  onChange={(e) => setName(e.target.value)} />
              </div>
              <div className="field full">
                <label htmlFor="ak-allow">allowed models</label>
                <ModelPicker models={routable?.models ?? []} value={allow} onChange={setAllow} />
              </div>
              <div className="field full">
                <label className="checkbox"><input type="checkbox" checked={allowUsage} onChange={(e) => setAllowUsage(e.target.checked)} /> allow usage reporting (GET /v1/usage)</label>
              </div>
            </div>
            {err && <div className="form-error">{err}</div>}
            <div className="row end">
              <button type="button" className="btn" onClick={closeAdd}>Cancel</button>
              <button className="btn primary" type="submit" disabled={!name.trim() || busy}>
                {busy ? "creating…" : "Create key"}
              </button>
            </div>
          </form>
        </Modal>
      )}

      {editing && (
        <KeyEdit k={editing} models={routable?.models ?? []} onSave={(d) => saveEdit(editing, d)} onClose={() => setEditing(null)} />
      )}
    </>
  );
}

interface KeyDraft { name: string; allow: string[]; rpm: number; usage: boolean; key: string; monthly: string }

/** Edit an existing inbound key: rename, scope, rate limit, usage permission,
 *  and optional secret rotation (blank key field = keep the stored secret). */
function KeyEdit({ k, models, onSave, onClose }: { k: KeyRow; models: RoutableModel[]; onSave: (d: KeyDraft) => void; onClose: () => void }) {
  const [d, setD] = useState<KeyDraft>(() => ({
    name: k.name, allow: k.allow[0] === "*" ? [] : k.allow, rpm: k.rpm, usage: k.usage !== false, key: "",
    monthly: k.monthly_usd && k.monthly_usd > 0 ? String(k.monthly_usd) : "", // "" = keep stored value
  }));
  return (
    <Modal title={`Edit key: ${k.name}`} onClose={onClose}>
      <form onSubmit={(e) => { e.preventDefault(); if (d.name.trim()) onSave(d); }} style={{ display: "grid", gap: 12 }}>
        <div className="form-grid">
          <div className="field full">
            <label htmlFor="ek-name">name</label>
            <input id="ek-name" value={d.name} required autoFocus onChange={(e) => setD({ ...d, name: e.target.value })} />
          </div>
          <div className="field full">
            <label htmlFor="ek-key">replace API key <span className="muted">(leave blank to keep current)</span></label>
            <input id="ek-key" type="password" value={d.key} placeholder="ar-…" autoComplete="off"
              onChange={(e) => setD({ ...d, key: e.target.value })} />
            <div className="field-hint">rotating a key changes its API key ID; clients must switch to the new value immediately</div>
          </div>
          <div className="field full">
            <label htmlFor="ek-allow">allowed models</label>
            <ModelPicker models={models} value={d.allow}
              onChange={(v) => setD({ ...d, allow: v })} />
          </div>
          <div className="field">
            <label htmlFor="ek-rpm">rpm limit</label>
            <input id="ek-rpm" type="number" min={0} value={d.rpm}
              onChange={(e) => setD({ ...d, rpm: Number(e.target.value) || 0 })} />
            <div className="field-hint">0 = unlimited</div>
          </div>
          <div className="field">
            <label htmlFor="ek-monthly">Monthly cap (USD)</label>
            <input id="ek-monthly" type="number" min={0} step="0.01" value={d.monthly}
              onChange={(e) => setD({ ...d, monthly: e.target.value })} />
            <div className="field-hint">empty = keep · 0 = unlimited</div>
          </div>
          <div className="field">
            <label>usage api</label>
            <label className="checkbox"><input type="checkbox" checked={d.usage}
              onChange={(e) => setD({ ...d, usage: e.target.checked })} /> allow GET /v1/usage</label>
          </div>
        </div>
        <div className="row end">
          <button type="button" className="btn" onClick={onClose}>Cancel</button>
          <button className="btn primary" type="submit" disabled={!d.name.trim()}>
            {d.key.trim() ? "Save & rotate key" : "Save changes"}
          </button>
        </div>
      </form>
    </Modal>
  );
}
