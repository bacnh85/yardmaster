import React, { Component, useEffect, useId, useRef, useState } from "react";
import { fmtN } from "./api";
import { copyText } from "./clipboard";
import { IconX } from "./icons";

export class ErrorBoundary extends Component<
  { resetKey?: string; children: React.ReactNode },
  { err: Error | null }
> {
  state: { err: Error | null } = { err: null };

  static getDerivedStateFromError(err: Error) {
    return { err };
  }

  componentDidCatch(_err: Error, _info: React.ErrorInfo) {
    // Fallback rendered declaratively below.
  }

  componentDidUpdate(prevProps: { resetKey?: string }) {
    if (prevProps.resetKey !== this.props.resetKey && this.state.err) {
      this.setState({ err: null });
    }
  }

  render() {
    if (this.state.err) {
      return (
        <div className="card error-card" role="alert">
          <h3>Something went wrong</h3>
          <p className="muted">{this.state.err.message || "Unexpected render error"}</p>
          <div>
            <button type="button" className="btn sm" onClick={() => this.setState({ err: null })}>
              Retry
            </button>
          </div>
        </div>
      );
    }
    return this.props.children;
  }
}

/* ---- loading / error / empty ---- */

export const Skeleton = ({ h = 16, w }: { h?: number; w?: number | string }) => (
  <div className="skeleton" style={{ height: h, width: w }} />
);

export const SkeletonCards = ({ n = 4 }: { n?: number }) => (
  <div className="grid stats">
    {Array.from({ length: n }, (_, i) => (
      <div className="card stat" key={i}>
        <Skeleton h={12} w="40%" />
        <div style={{ height: 8 }} />
        <Skeleton h={24} w="60%" />
      </div>
    ))}
  </div>
);

export function ErrorBanner({ msg, onRetry }: { msg: string; onRetry?: () => void }) {
  return (
    <div className="error-banner" role="alert">
      <span>couldn&apos;t load data: {msg}</span>
      {onRetry && <button type="button" className="btn sm" onClick={onRetry}>retry</button>}
    </div>
  );
}

export const Empty = ({ children }: { children: React.ReactNode }) => (
  <div className="empty">{children}</div>
);

/* ---- cards / badges ---- */

export function StatCard({ label, value, sub, tone }: { label: string; value: string; sub?: string; tone?: "ok" | "warn" | "danger" }) {
  const cls = tone === "danger" ? "stat danger" : tone === "warn" ? "stat warn" : tone === "ok" ? "stat ok" : "stat";
  return (
    <div className={`card ${cls}`}>
      <div className="label">{label}</div>
      <div className="value num">{value}</div>
      {sub && <div className="sub">{sub}</div>}
    </div>
  );
}

export function StatusBadge({ status }: { status: number }) {
  const cls = status < 300 ? "ok" : status < 500 ? "warn" : "danger";
  return <span className={`badge ${cls} num`}>{status}</span>;
}

/* ---- modal ---- */

let openModals = 0;
let prevBodyOverflow = "";
const FOCUSABLE =
  'a[href], button:not([disabled]), input:not([disabled]):not([type="hidden"]), select:not([disabled]), textarea:not([disabled]), [tabindex]';

function isTabbableIn(el: HTMLElement, container: HTMLElement): boolean {
  if (el.tabIndex < 0 || el.matches(":disabled")) return false;
  let p: HTMLElement | null = el;
  while (p && p !== container) {
    if (p.hasAttribute("hidden")) return false;
    const cs = getComputedStyle(p);
    if (cs.display === "none" || cs.visibility === "hidden") return false;
    p = p.parentElement;
  }
  return true;
}

export function Modal({ title, onClose, children, wide }: {
  title: string; onClose: () => void; children: React.ReactNode; wide?: boolean;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const close = useRef(onClose);
  close.current = onClose; // Escape/overlay always see the latest onClose
  const titleId = useId();
  // Capture trigger activeElement on initial render BEFORE React commits child autoFocus.
  const prevRef = useRef<HTMLElement | null | undefined>(undefined);
  if (prevRef.current === undefined) {
    prevRef.current = typeof document !== "undefined" ? (document.activeElement as HTMLElement | null) : null;
  }
  useEffect(() => {
    // Focus the dialog (unless a child grabbed focus, e.g. autoFocus inputs);
    // trap Tab/Escape on the topmost dialog in DOM order (immune to React's
    // bottom-up child->parent useEffect mounting order), lock body scroll, and
    // restore focus to the trigger on close.
    if (openModals === 0) prevBodyOverflow = document.body.style.overflow;
    openModals++;
    document.body.style.overflow = "hidden";

    if (ref.current && !ref.current.contains(document.activeElement)) ref.current.focus();
    const k = (e: KeyboardEvent) => {
      const dialogs = document.querySelectorAll('[role="dialog"]');
      if (dialogs.length > 0 && dialogs[dialogs.length - 1] !== ref.current) return;
      if (e.key === "Escape") {
        e.preventDefault();
        close.current();
        return;
      }
      if (e.key === "Tab" && !e.ctrlKey && !e.metaKey && !e.altKey && ref.current) {
        const els = [...ref.current.querySelectorAll<HTMLElement>(FOCUSABLE)].filter(
          (el) => isTabbableIn(el, ref.current!),
        );
        if (els.length === 0) {
          e.preventDefault();
          ref.current.focus();
          return;
        }
        const first = els[0];
        const last = els[els.length - 1];
        const cur = document.activeElement as HTMLElement | null;
        const curIdx = cur ? els.indexOf(cur) : -1;
        if (curIdx < 0) {
          e.preventDefault();
          (e.shiftKey ? last : first).focus();
        } else if (e.shiftKey && curIdx === 0) {
          e.preventDefault();
          last.focus();
        } else if (!e.shiftKey && curIdx === els.length - 1) {
          e.preventDefault();
          first.focus();
        }
      }
    };
    window.addEventListener("keydown", k);
    return () => {
      window.removeEventListener("keydown", k);
      openModals = Math.max(0, openModals - 1);
      if (openModals === 0) document.body.style.overflow = prevBodyOverflow;
      const prev = prevRef.current;
      if (prev && prev.isConnected) prev.focus?.();
    };
  }, []);
  return (
    <div className="modal-overlay" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <div ref={ref} tabIndex={-1} className={`modal ${wide ? "wide" : ""}`} role="dialog" aria-modal="true" aria-labelledby={titleId}>
        <div className="modal-head">
          <h3 id={titleId}>{title}</h3>
          <button type="button" className="icon-btn" onClick={onClose} aria-label="close"><IconX /></button>
        </div>
        <div className="modal-body">{children}</div>
      </div>
    </div>
  );
}

export function Confirm({ title, body, danger, action, onDone }: {
  title: string; body: React.ReactNode; danger?: boolean; action: string;
  onDone: (ok: boolean) => void;
}) {
  return (
    <Modal title={title} onClose={() => onDone(false)}>
      <div style={{ display: "grid", gap: 12 }}>
        <div>{body}</div>
        <div className="row end">
          <button type="button" className="btn" onClick={() => onDone(false)}>Cancel</button>
          <button type="button" className={`btn ${danger ? "danger solid" : "primary"}`} onClick={() => onDone(true)}>{action}</button>
        </div>
      </div>
    </Modal>
  );
}

/* ---- toasts ---- */

interface ToastItem { id: number; msg: string; kind: "ok" | "err" }
let pushToast: ((msg: string, kind?: "ok" | "err") => void) | null = null;
let nextToastId = 1;

export const toast = (msg: string, kind: "ok" | "err" = "ok") => pushToast?.(msg, kind);

export function Toaster() {
  const [items, setItems] = useState<ToastItem[]>([]);
  const timers = useRef(new Map<number, ReturnType<typeof setTimeout>>());

  const dismiss = (id: number) => {
    const t = timers.current.get(id);
    if (t) {
      clearTimeout(t);
      timers.current.delete(id);
    }
    setItems((a) => a.filter((i) => i.id !== id));
  };

  useEffect(() => {
    pushToast = (msg, kind = "ok") => {
      const id = nextToastId++;
      setItems((a) => [...a, { id, msg, kind }]);
      const t = setTimeout(() => {
        timers.current.delete(id);
        setItems((a) => a.filter((i) => i.id !== id));
      }, 3500);
      timers.current.set(id, t);
    };
    return () => {
      pushToast = null;
      for (const t of timers.current.values()) clearTimeout(t);
      timers.current.clear();
    };
  }, []);
  if (items.length === 0) return null;
  return (
    <div className="toaster" aria-live="polite">
      {items.map((i) => (
        <div key={i.id} role={i.kind === "err" ? "alert" : "status"} className={`toast ${i.kind}`}>
          <span>{i.msg}</span>
          <button type="button" className="toast-x" aria-label="dismiss" onClick={() => dismiss(i.id)}>
            <IconX size={12} />
          </button>
        </div>
      ))}
    </div>
  );
}

/* ---- page header ---- */

export function PageHead({ title, desc, children }: { title: string; desc?: string; children?: React.ReactNode }) {
  return (
    <div className="page-head">
      <div>
        <h2>{title}</h2>
        {desc && <div className="page-desc">{desc}</div>}
      </div>
      {children && <div className="page-actions">{children}</div>}
    </div>
  );
}

/* ---- copy button ---- */

export function CopyBtn({ text, what }: { text: string; what: string }) {
  const [done, setDone] = useState(false);
  const mounted = useRef(true);
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  useEffect(() => () => {
    mounted.current = false;
    if (timer.current) clearTimeout(timer.current);
  }, []);
  return (
    <button type="button" className="btn sm" onClick={() => {
      copyText(text).then(() => {
        if (!mounted.current) return;
        setDone(true);
        if (timer.current) clearTimeout(timer.current);
        timer.current = setTimeout(() => { setDone(false); timer.current = null; }, 1500);
      }).catch(() => toast(`could not copy ${what}`, "err"));
    }}>
      {done ? "copied" : `copy ${what}`}
    </button>
  );
}

export const ErrCell = ({ err }: { err: string }) =>
  err ? <span className="err mono" title={err}>{err.slice(0, 60)}{err.length > 60 ? "…" : ""}</span> : null;

export const fmtPct = (n: number, d: number) => (d > 0 ? `${Math.round((n / d) * 100)}%` : "–");
// tok_in is stored cache-EXCLUSIVE (anthropic reports input_tokens as the uncached
// remainder; the openai path subtracts cached for cost accounting) — total input
// adds the cached parts back. Single source for card, tables and the ratio.
export const totalInput = (s: { tok_in: number; cache_read: number; cache_write?: number }) =>
  s.tok_in + s.cache_read + (s.cache_write ?? 0);
export const cacheHitPct = (s: { cache_read: number; tok_in: number; cache_write?: number }) => {
  const total = totalInput(s);
  return total > 0 ? Math.round((s.cache_read / total) * 100) : 0;
};

export { fmtN };
