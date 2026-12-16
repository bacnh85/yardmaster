// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ErrorBoundary } from "./components";
import { LiveTab } from "./tabs/LiveTab";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;

beforeEach(() => {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("ErrorBoundary", () => {
  it("catches render errors, resets on Retry, and resets on resetKey change", () => {
    vi.spyOn(console, "error").mockImplementation(() => {});
    let shouldThrow = true;
    const Bomb = () => {
      if (shouldThrow) throw new Error("boom");
      return <div>recovered</div>;
    };

    act(() => root.render(
      <ErrorBoundary resetKey="a">
        <Bomb />
      </ErrorBoundary>,
    ));
    expect(host.textContent).toContain("Something went wrong");
    expect(host.textContent).toContain("boom");

    shouldThrow = false;
    const retry = host.querySelector("button")!;
    act(() => { retry.dispatchEvent(new MouseEvent("click", { bubbles: true })); });
    expect(host.textContent).toBe("recovered");

    // Re-trigger and recover via resetKey change (tab switch).
    shouldThrow = true;
    act(() => root.render(
      <ErrorBoundary resetKey="a">
        <Bomb />
      </ErrorBoundary>,
    ));
    expect(host.textContent).toContain("Something went wrong");

    shouldThrow = false;
    act(() => root.render(
      <ErrorBoundary resetKey="b">
        <Bomb />
      </ErrorBoundary>,
    ));
    expect(host.textContent).toBe("recovered");
  });
});

describe("LiveTab SSE auth expiry", () => {
  it("closes EventSource and dispatches auth:unauthorized when session expires", async () => {
    let instance!: {
      onopen: (() => void) | null;
      onerror: (() => void) | null;
      close: ReturnType<typeof vi.fn>;
    };
    class FakeEventSource {
      onopen: (() => void) | null = null;
      onmessage: ((e: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      close = vi.fn();
      constructor(_url: string) {
        instance = this;
      }
    }
    vi.stubGlobal("EventSource", FakeEventSource);
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ authenticated: false }), { status: 200 })));

    const on401 = vi.fn();
    window.addEventListener("auth:unauthorized", on401);
    try {
      await act(async () => root.render(<LiveTab />));
      await act(async () => { instance.onerror?.(); });
      expect(instance.close).toHaveBeenCalledTimes(1);
      expect(on401).toHaveBeenCalledTimes(1);
    } finally {
      window.removeEventListener("auth:unauthorized", on401);
    }
  });
});
