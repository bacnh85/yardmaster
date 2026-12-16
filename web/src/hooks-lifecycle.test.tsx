// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useApi, usePoll } from "./hooks";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;

beforeEach(() => {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  vi.useFakeTimers();
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  Object.defineProperty(document, "hidden", { configurable: true, value: false });
});

describe("useApi lifecycle", () => {
  it("aborts the previous request on path change and ignores stale responses", async () => {
    let resolveFirst!: (r: Response) => void;
    let firstSignal: AbortSignal | null | undefined;
    const fetchMock = vi.fn((input: string | URL | Request, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/first")) {
        firstSignal = init?.signal;
        return new Promise<Response>((res) => { resolveFirst = res; });
      }
      return Promise.resolve(new Response(JSON.stringify({ tag: "second" }), { status: 200 }));
    });
    vi.stubGlobal("fetch", fetchMock);

    const Probe = ({ path }: { path: string | null }) => {
      const { data, loading } = useApi<{ tag: string }>(path);
      return <div>{loading ? "loading" : data?.tag ?? "none"}</div>;
    };

    await act(async () => root.render(<Probe path="first" />));
    expect(firstSignal?.aborted).toBe(false);

    await act(async () => root.render(<Probe path="second" />));
    expect(firstSignal?.aborted).toBe(true);
    expect(host.textContent).toBe("second");

    // Stale first response resolving afterwards must not overwrite newer data.
    await act(async () => {
      resolveFirst(new Response(JSON.stringify({ tag: "stale-first" }), { status: 200 }));
    });
    expect(host.textContent).toBe("second");

    // Null path stays non-loading and ignores any late resolution from prior path.
    await act(async () => root.render(<Probe path={null} />));
    expect(host.textContent).toBe("second");

    // Transitioning null -> non-null when no prior data existed enters loading state first.
    let resolveLate!: (r: Response) => void;
    fetchMock.mockImplementationOnce(() => new Promise<Response>((res) => { resolveLate = res; }));
    const ProbeFresh = ({ path }: { path: string | null }) => {
      const { data, loading } = useApi<{ tag: string }>(path);
      return <div>{loading ? "loading" : data?.tag ?? "idle"}</div>;
    };
    const host2 = document.createElement("div");
    const root2 = createRoot(host2);
    try {
      await act(async () => root2.render(<ProbeFresh path={null} />));
      expect(host2.textContent).toBe("idle");
      await act(async () => root2.render(<ProbeFresh path="later" />));
      expect(host2.textContent).toBe("loading");
      await act(async () => {
        resolveLate(new Response(JSON.stringify({ tag: "arrived" }), { status: 200 }));
      });
      expect(host2.textContent).toBe("arrived");
    } finally {
      act(() => root2.unmount());
      host2.remove();
    }
  });
});

describe("usePoll lifecycle", () => {
  it("does not double-fetch on mount, skips hidden intervals, catches up on visibility, and stops when disabled", () => {
    const fn = vi.fn();
    const Probe = ({ enabled }: { enabled: boolean }) => {
      usePoll(fn, 1000, enabled);
      return null;
    };

    act(() => root.render(<Probe enabled={true} />));
    expect(fn).toHaveBeenCalledTimes(0);

    act(() => { vi.advanceTimersByTime(1000); });
    expect(fn).toHaveBeenCalledTimes(1);

    Object.defineProperty(document, "hidden", { configurable: true, value: true });
    act(() => { vi.advanceTimersByTime(3000); });
    expect(fn).toHaveBeenCalledTimes(1);

    Object.defineProperty(document, "hidden", { configurable: true, value: false });
    act(() => { document.dispatchEvent(new Event("visibilitychange")); });
    expect(fn).toHaveBeenCalledTimes(2);

    act(() => root.render(<Probe enabled={false} />));
    act(() => { vi.advanceTimersByTime(3000); });
    expect(fn).toHaveBeenCalledTimes(2);
  });
});
