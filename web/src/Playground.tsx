import { useEffect, useRef, useState } from "react";
import { post, type ProbeResult } from "./api";
import { Empty } from "./components";
import { IconPlay } from "./icons";

const isAbortError = (e: unknown): boolean =>
  typeof e === "object" && e !== null && (e as { name?: string }).name === "AbortError";

/** One selectable playground target: a config provider (key source) + its models. */
export interface PgTarget {
  provider: string; // config provider name (key source)
  models: string[];
  connections: { label: string; suffix: string; disabled?: boolean }[]; // key picker options
  // OAuth-backed providers pick an ACCOUNT instead of a static key: the
  // server's key_index addresses the enabled account list in config order.
  accounts?: { name: string; disabled: boolean }[];
}

/** Shared chat playground: model + key pickers, conversation thread, Enter-to-send.
 *  Used by the Models tab and provider detail pages. Single-turn threads POST
 *  the legacy `prompt` shape; multi-turn threads POST `messages`. */
export function Playground({ targets, model, onModel }: {
  targets: PgTarget[];
  model: string;
  onModel: (m: string) => void;
}) {
  const thread = useRef<{ role: "user" | "assistant"; text: string }[]>([]);
  const [ver, setVer] = useState(0); // thread is a ref so a busy re-render never resets it
  const [input, setInput] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const [last, setLast] = useState<ProbeResult | null>(null);
  const target = targets.find((t) => t.models.includes(model)) ?? targets.find((t) => t.models.length > 0) ?? targets[0];
  const [provider, setProvider] = useState(target?.provider ?? "");
  const [keyIndex, setKeyIndex] = useState(0);
  const listRef = useRef<HTMLDivElement>(null);
  const abortRef = useRef<AbortController | null>(null);
  const rafRef = useRef<number | null>(null);
  useEffect(() => () => {
    abortRef.current?.abort();
    if (rafRef.current !== null) cancelAnimationFrame(rafRef.current);
  }, []);

  const effProvider = targets.some((t) => t.provider === provider) ? provider : target?.provider ?? "";
  const effTarget = targets.find((t) => t.provider === effProvider);
  // One picker for both credential kinds: oauth providers list their enabled
  // accounts, static providers their key labels.
  const keys = effTarget?.accounts?.length
    ? effTarget.accounts.filter((a) => !a.disabled).map((a) => ({ label: a.name, suffix: "" }))
    : effTarget?.connections ?? [];
  const selectedKeyIndex = Math.min(keyIndex, Math.max(0, keys.length - 1));
  const modelOptions = targets.find((t) => t.provider === effProvider)?.models ?? [];
  // catalog-only/wildcard test (pgTargetsFor fallback): the tested id isn't in
  // the provider's exposed list — keep it selectable so the picker shows it
  const opts = model === "" || modelOptions.includes(model) ? modelOptions : [model, ...modelOptions];

  const scrollToBottom = () => {
    if (rafRef.current !== null) cancelAnimationFrame(rafRef.current);
    rafRef.current = requestAnimationFrame(() => {
      rafRef.current = null;
      const el = listRef.current;
      if (!el) return;
      if (typeof el.scrollTo === "function") el.scrollTo({ top: el.scrollHeight });
      else el.scrollTop = el.scrollHeight;
    });
  };

  const send = async () => {
    const text = input.trim();
    if (!text || busy || !model || !effProvider) return;
    abortRef.current?.abort();
    const ctrl = new AbortController();
    abortRef.current = ctrl;
    const messages = [...thread.current, { role: "user" as const, text }];
    thread.current = messages;
    setInput(""); setBusy(true); setErr(""); setVer((v) => v + 1);
    scrollToBottom();
    try {
      const single = messages.length === 1 && messages[0].role === "user";
      const body = single
        ? { provider: effProvider, model, prompt: messages[0].text, key_index: selectedKeyIndex }
        : { provider: effProvider, model, messages: messages.map((m) => ({ role: m.role, content: m.text })), key_index: selectedKeyIndex };
      const res = (await post("playground", body, ctrl.signal)) as ProbeResult;
      if (ctrl.signal.aborted) return;
      thread.current = [...messages, { role: "assistant" as const, text: res.text || "(empty response)" }];
      setLast(res);
    } catch (e) {
      if (!isAbortError(e)) {
        setErr(String(e instanceof Error ? e.message : e).slice(0, 200));
      }
      thread.current = messages;
    } finally {
      if (abortRef.current === ctrl) abortRef.current = null;
      setBusy(false);
      setVer((v) => v + 1);
      scrollToBottom();
    }
  };

  const clearThread = () => {
    if (busy) return;
    thread.current = [];
    setErr("");
    setLast(null);
    setVer((v) => v + 1);
  };

  // wildcard providers (models: []) serve everything — only a missing target
  // blocks the playground
  if (targets.length === 0) {
    return <Empty>this provider has no exposed models yet — expose one above, then test it here</Empty>;
  }
  return (
    <div className="pg">
      <div className="pg-pickers">
        <div className="field">
          <label htmlFor="pg-model">model</label>
          <select id="pg-model" value={opts.includes(model) ? model : opts[0]}
            onChange={(e) => onModel(e.target.value)}>
            {opts.map((m) => <option key={m} value={m}>{m}</option>)}
          </select>
        </div>
        <div className="field">
          <label htmlFor="pg-key">Select key</label>
          <select id="pg-key" value={selectedKeyIndex}
            onChange={(e) => setKeyIndex(Number(e.target.value))}>
            {keys.map((c, i) => <option key={`${c.suffix}-${i}`} value={i}>{c.label || "key"} …{c.suffix}</option>)}
          </select>
        </div>
        <div className="field" style={{ alignSelf: "end" }}>
          <button type="button" className="btn sm" onClick={clearThread} disabled={busy || thread.current.length === 0}>Clear</button>
        </div>
      </div>
      <div className="pg-thread" ref={listRef} aria-live="polite" aria-label="conversation">
        {thread.current.length === 0 && !busy && (
          <Empty>Send a message to start the conversation · Shift+Enter for newline · Enter to send</Empty>
        )}
        {thread.current.map((m, i) => (
          <div key={i} className={`pg-msg ${m.role}`}>
            <span className="pg-role">{m.role === "user" ? "you" : "assistant"}</span>
            <div className="pg-text">{m.text}</div>
          </div>
        ))}
        {busy && <div className="faint pg-thinking">thinking…</div>}
      </div>
      {err && <div className="form-error">{err}</div>}
      {last && thread.current[thread.current.length - 1]?.role === "assistant" && (
        <div className="provider-meta pg-metrics">
          <span><span className="muted">tokens:</span> {last.tok_in} in / {last.tok_out} out</span>
          <span><span className="muted">TTFT:</span> {last.ttft_ms}ms</span>
          <span><span className="muted">duration:</span> {last.dur_ms}ms</span>
          <span><span className="muted">est. cost:</span> ${last.cost_usd.toFixed(6)}</span>
        </div>
      )}
      <form className="pg-input" onSubmit={(e) => { e.preventDefault(); send(); }}>
        <textarea rows={1} aria-label="message" placeholder="Send a message…"
          value={input} disabled={busy}
          onChange={(e) => setInput(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter" && !e.shiftKey) { e.preventDefault(); send(); }
          }} />
        {busy && (
          <button className="btn sm" type="button" onClick={() => abortRef.current?.abort()}>Stop</button>
        )}
        <button className="btn primary" type="submit" disabled={busy || !input.trim()}
          title="send (Enter)"><IconPlay size={14} /></button>
      </form>
    </div>
  );
}
