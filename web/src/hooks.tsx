import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { get } from "./api";

const isAbortError = (e: unknown): boolean =>
  typeof e === "object" && e !== null && (e as { name?: string }).name === "AbortError";

/** Run fn on an interval while enabled & document is visible; catches up once when tab becomes visible. */
export function usePoll(fn: () => void, ms: number, enabled = true) {
  const fnRef = useRef(fn);
  fnRef.current = fn;
  useEffect(() => {
    if (!enabled) return;
    let missed = false;
    const tick = () => {
      if (typeof document !== "undefined" && document.hidden) {
        missed = true;
        return;
      }
      fnRef.current();
    };
    const t = setInterval(tick, ms);
    const onVis = () => {
      if (typeof document !== "undefined" && !document.hidden && missed) {
        missed = false;
        fnRef.current();
      }
    };
    if (typeof document !== "undefined") {
      document.addEventListener("visibilitychange", onVis);
    }
    return () => {
      clearInterval(t);
      if (typeof document !== "undefined") {
        document.removeEventListener("visibilitychange", onVis);
      }
    };
  }, [ms, enabled]);
}

/** Force a re-render every `ms` (for ticking elapsed times) while enabled and tab is visible. */
export function useTick(ms = 1000, enabled = true) {
  const [, setN] = useState(0);
  useEffect(() => {
    if (!enabled) return;
    const t = setInterval(() => {
      if (typeof document === "undefined" || !document.hidden) {
        setN((n) => n + 1);
      }
    }, ms);
    const onVis = () => {
      if (typeof document !== "undefined" && !document.hidden) {
        setN((n) => n + 1);
      }
    };
    if (typeof document !== "undefined") {
      document.addEventListener("visibilitychange", onVis);
    }
    return () => {
      clearInterval(t);
      if (typeof document !== "undefined") {
        document.removeEventListener("visibilitychange", onVis);
      }
    };
  }, [ms, enabled]);
}

export interface ApiState<T> {
  data: T | null;
  error: string;
  loading: boolean;
  reload: () => void;
}

/** Fetch an admin API path with request cancellation & stale-response protection. */
export function useApi<T>(path: string | null): ApiState<T> {
  const [data, setData] = useState<T | null>(null);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(Boolean(path));
  const seqRef = useRef(0);
  const hasDataRef = useRef(false);
  const ctrlRef = useRef<AbortController | null>(null);
  const load = useCallback(() => {
    ctrlRef.current?.abort();
    const seq = ++seqRef.current;
    if (!path) {
      ctrlRef.current = null;
      setLoading(false);
      return;
    }
    if (!hasDataRef.current) {
      setLoading(true);
    }
    const ctrl = new AbortController();
    ctrlRef.current = ctrl;
    get(path, ctrl.signal)
      .then((d: T) => {
        if (seq !== seqRef.current) return;
        hasDataRef.current = true;
        setData(d);
        setError("");
        setLoading(false);
      })
      .catch((e: unknown) => {
        if (seq !== seqRef.current || isAbortError(e)) return;
        setError(String(e instanceof Error ? e.message : e));
        setLoading(false);
      });
  }, [path]);
  useEffect(() => { load(); }, [load]);
  useEffect(() => () => {
    seqRef.current++;
    ctrlRef.current?.abort();
  }, []);
  return { data, error, loading, reload: load };
}

/** Click-to-sort table state. `th` renders a sortable header cell. */
export function useSorted<T extends object>(rows: T[], initialKey: keyof T, initialDir: 1 | -1 = -1) {
  const [key, setKey] = useState<keyof T>(initialKey);
  const [dir, setDir] = useState<1 | -1>(initialDir);
  const sort = (k: keyof T) => (key === k ? setDir((d) => (d === 1 ? -1 : 1)) : (setKey(k), setDir(-1)));
  const sorted = useMemo(() => {
    return [...rows].sort((a, b) => cmpVals(a[key], b[key], dir));
  }, [rows, key, dir]);
  const th = (k: keyof T, label: string, num = false, cls = "") => (
    <th
      className={`${num ? "n " : ""}sortable${cls ? ` ${cls}` : ""}`}
      aria-sort={key === k ? (dir === 1 ? "ascending" : "descending") : "none"}
      tabIndex={0}
      onClick={() => sort(k)}
      onKeyDown={(e) => (e.key === "Enter" || e.key === " ") && (e.preventDefault(), sort(k))}
    >
      {label}
      <span className="sort-ind" aria-hidden>{key === k ? (dir === 1 ? "▲" : "▼") : "↕"}</span>
    </th>
  );
  return { sorted, th };
}

/** Sort comparator: numbers numeric, strings lexical, null/undefined last regardless of dir. */
export const cmpVals = (x: unknown, y: unknown, dir: 1 | -1 = 1) => {
  if (x == null || y == null) return (x == null ? 1 : 0) - (y == null ? 1 : 0);
  const c = typeof x === "number" && typeof y === "number" ? x - y : String(x).localeCompare(String(y));
  return c * dir;
};
