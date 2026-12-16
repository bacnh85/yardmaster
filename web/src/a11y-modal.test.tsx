// @vitest-environment jsdom
import { act, useState } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
vi.mock("uplot", () => ({ default: class {} }));
import App from "./App";
import { Modal } from "./components";
import { ModelPicker } from "./ModelPicker";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;

beforeEach(() => {
  document.body.style.overflow = "auto";
  delete document.documentElement.dataset.theme;
  localStorage.removeItem("ar-theme");
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  document.body.style.overflow = "";
  delete document.documentElement.dataset.theme;
  localStorage.removeItem("ar-theme");
  document.querySelector('meta[name="theme-color"]')?.remove();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("Modal accessibility & scroll lock", () => {
  it("sets aria-labelledby, traps Tab focus, closes topmost on Escape, and restores scroll lock across nested modals", () => {
    const outerClose = vi.fn();
    const innerClose = vi.fn();
    const Harness = () => {
      const [showOuter, setShowOuter] = useState(true);
      const [showInner, setShowInner] = useState(true);
      return (
        <>
          <button type="button" id="opener">Open modal</button>
          {showOuter && (
            <Modal title="Outer Dialog" onClose={() => { outerClose(); setShowOuter(false); }}>
              <button type="button" id="outer-btn">Outer action</button>
              {showInner && (
                <Modal title="Inner Dialog" onClose={() => { innerClose(); setShowInner(false); }}>
                  <div hidden><button type="button" id="inner-anc-hidden">Hidden</button></div>
                  <button type="button" style={{ display: "none" }} id="inner-disp-none">None</button>
                  <button type="button" style={{ visibility: "hidden" }} id="inner-vis-hidden">Vis</button>
                  <input type="hidden" id="inner-hidden-input" value="x" />
                  <button type="button" tabIndex={-2} id="inner-neg-tab">NegTab</button>
                  <button type="button" id="inner-last">Confirm</button>
                </Modal>
              )}
            </Modal>
          )}
        </>
      );
    };

    act(() => root.render(<Harness />));
    expect(document.body.style.overflow).toBe("hidden");

    const dialogs = [...document.querySelectorAll<HTMLElement>('[role="dialog"]')];
    expect(dialogs).toHaveLength(2);
    for (const d of dialogs) {
      expect(d.getAttribute("aria-modal")).toBe("true");
      const labelId = d.getAttribute("aria-labelledby")!;
      const heading = document.getElementById(labelId);
      expect(heading?.tagName).toBe("H3");
    }

    // Focus trap skips hidden / invisible / input[type=hidden] / negative-tabindex controls.
    const inner = dialogs[1];
    const closeBtn = inner.querySelector<HTMLButtonElement>('button[aria-label="close"]')!;
    const lastBtn = inner.querySelector<HTMLButtonElement>("#inner-last")!;
    lastBtn.focus();
    act(() => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "Tab", bubbles: true, cancelable: true }));
    });
    expect(document.activeElement).toBe(closeBtn);

    act(() => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "Tab", shiftKey: true, bubbles: true, cancelable: true }));
    });
    expect(document.activeElement).toBe(lastBtn);

    // Escape closes only the inner dialog; outer stays open and scroll lock remains "hidden".
    act(() => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
    });
    expect(innerClose).toHaveBeenCalledTimes(1);
    expect(outerClose).not.toHaveBeenCalled();
    expect(document.body.style.overflow).toBe("hidden");

    // Unmounting restores previous body overflow.
    act(() => root.unmount());
    expect(document.body.style.overflow).toBe("auto");
  });

  it("restores focus to opener trigger even when child uses autoFocus", () => {
    const Harness = () => {
      const [open, setOpen] = useState(false);
      return (
        <>
          <button type="button" id="trigger" onClick={() => setOpen(true)}>Open</button>
          {open && (
            <Modal title="AutoFocus Dialog" onClose={() => setOpen(false)}>
              <input id="af-input" autoFocus />
            </Modal>
          )}
        </>
      );
    };

    act(() => root.render(<Harness />));
    const trigger = host.querySelector<HTMLButtonElement>("#trigger")!;
    trigger.focus();
    expect(document.activeElement).toBe(trigger);

    act(() => { trigger.click(); });
    const afInput = document.querySelector<HTMLInputElement>("#af-input")!;
    expect(afInput).toBeTruthy();
    expect(document.activeElement).toBe(afInput);

    act(() => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
    });
    expect(document.querySelector('[role="dialog"]')).toBeNull();
    expect(document.activeElement).toBe(trigger);
  });
});

describe("ModelPicker IDs, truncation hint, and case-insensitive family search", () => {
  it("generates unique mp-all and row IDs across multiple instances and filters family case-insensitively", () => {
    const many = Array.from({ length: 205 }, (_, i) => ({ id: `m-${i}`, family: "chat" }));
    act(() => root.render(
      <>
        <ModelPicker
          models={[
            { id: "a/b", family: "chat" },
            { id: "a_b", family: "Decision" },
            ...many,
          ]}
          value={["a/b"]}
          onChange={() => {}}
        />
        <ModelPicker
          models={[{ id: "c", family: "chat" }]}
          value={["c"]}
          onChange={() => {}}
        />
      </>,
    ));

    const allToggles = [...host.querySelectorAll<HTMLInputElement>('input[id^="mp-all"]')];
    expect(allToggles).toHaveLength(2);
    expect(allToggles[0].id).not.toBe(allToggles[1].id);
    // Overflow hint shown even when query is empty.
    expect(host.textContent).toContain("refine search — 200+ matches");

    const checkboxes = [...host.querySelectorAll<HTMLInputElement>('.mp-list input[type="checkbox"]')];
    expect(checkboxes[0].id).not.toBe(checkboxes[1].id);
    for (const cb of checkboxes.slice(0, 3)) {
      expect(host.querySelector(`label[for="${CSS.escape(cb.id)}"]`)).toBeTruthy();
    }

    const search = host.querySelector<HTMLInputElement>('input[type="search"]')!;
    const proto = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value");
    act(() => {
      proto?.set?.call(search, "dEcIsIoN");
      search.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const firstPicker = host.querySelector<HTMLElement>(".mp")!;
    const labels = [...firstPicker.querySelectorAll('.mp-list .mp-row .mono')].map((n) => n.textContent);
    expect(labels).toEqual(["a_b"]);
  });
});

describe("App skip link & theme-color sync", () => {
  it("renders skip link to #main-content and syncs meta theme-color on theme toggle", async () => {
    const meta = document.createElement("meta");
    meta.name = "theme-color";
    meta.content = "#115E59";
    document.head.appendChild(meta);

    vi.stubGlobal("EventSource", class { close() {} });
    vi.stubGlobal("fetch", vi.fn(async (input: string | URL | Request) => {
      const url = String(input);
      if (url.endsWith("/admin/auth/status")) {
        return new Response(JSON.stringify({
          authenticated: true, auth_type: "password", password_enabled: true,
          sso_enabled: false, sso_provider_name: "SSO", sso_auto_redirect: false,
        }), { status: 200 });
      }
      if (url.endsWith("/admin/api/version")) {
        return new Response(JSON.stringify({ version: "test" }), { status: 200 });
      }
      return new Response(JSON.stringify({ summary: { inflight: 0, total: 0 } }), { status: 200 });
    }));

    await act(async () => root.render(<App />));
    const skip = host.querySelector<HTMLAnchorElement>("a.skip-link");
    const main = host.querySelector<HTMLElement>("main#main-content");
    expect(skip?.getAttribute("href")).toBe("#main-content");
    expect(main?.getAttribute("tabindex")).toBe("-1");
    expect(meta.content).toBe("#115E59");

    const toggle = host.querySelector<HTMLButtonElement>('button[aria-label="toggle theme"]')!;
    await act(async () => { toggle.dispatchEvent(new MouseEvent("click", { bubbles: true })); });
    expect(document.documentElement.dataset.theme).toBe("dark");
    expect(meta.content).toBe("#1C1917");
  });
});
