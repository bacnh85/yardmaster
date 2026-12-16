// @vitest-environment jsdom
import { act, StrictMode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
vi.mock("uplot", () => ({ default: class {} }));
import App, { Login } from "./App";
import type { AuthStatus } from "./api";

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement | undefined;
let root: Root | undefined;

beforeEach(() => {
  history.replaceState(null, "", "/");
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  vi.unstubAllGlobals();
  history.replaceState(null, "", "/");
});

const baseAuth = (patch: Partial<AuthStatus> = {}): AuthStatus => ({
  authenticated: false,
  password_enabled: true,
  sso_enabled: false,
  sso_provider_name: "Pocket ID",
  sso_auto_redirect: false,
  ...patch,
});

describe("Login SSO modes", () => {
  it("renders both SSO button and password form when both are enabled", async () => {
    const nav = vi.fn();
    await act(async () => {
      root?.render(<Login auth={baseAuth({ sso_enabled: true })} onOk={() => {}} navigateTo={nav} />);
    });
    const ssoBtn = [...document.querySelectorAll("button")].find((b) => (b.textContent ?? "").includes("Sign in with Pocket ID"));
    const pwInput = document.querySelector('input[type="password"]');
    expect(ssoBtn).toBeTruthy();
    expect(pwInput).toBeTruthy();
    expect(nav).not.toHaveBeenCalled();

    await act(async () => {
      ssoBtn?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    });
    expect(nav).toHaveBeenCalledWith("/admin/auth/login?next=%2F");
  });

  it("hides password form when password_enabled is false and auto-redirects when no error/logout", async () => {
    const nav = vi.fn();
    await act(async () => {
      root?.render(<Login auth={baseAuth({ sso_enabled: true, password_enabled: false })} onOk={() => {}} navigateTo={nav} />);
    });
    expect(document.querySelector('input[type="password"]')).toBeNull();
    expect(nav).toHaveBeenCalledWith("/admin/auth/login?next=%2F");
  });

  it("shows friendly error for auth_error=unauthorized and suppresses auto-redirect even under StrictMode", async () => {
    history.replaceState(null, "", "/?auth_error=unauthorized");
    const nav = vi.fn();
    await act(async () => {
      root?.render(
        <StrictMode>
          <Login auth={baseAuth({ sso_enabled: true, sso_auto_redirect: true, password_enabled: false })} onOk={() => {}} navigateTo={nav} />
        </StrictMode>,
      );
    });
    expect(nav).not.toHaveBeenCalled();
    expect(document.querySelector(".error")?.textContent).toContain("not authorized");
    expect(location.search).toBe("");
  });

  it("shows signed-out banner on logged_out=1 and suppresses auto-redirect even under StrictMode", async () => {
    history.replaceState(null, "", "/?logged_out=1");
    const nav = vi.fn();
    await act(async () => {
      root?.render(
        <StrictMode>
          <Login auth={baseAuth({ sso_enabled: true, sso_auto_redirect: true })} onOk={() => {}} navigateTo={nav} />
        </StrictMode>,
      );
    });
    expect(nav).not.toHaveBeenCalled();
    expect(document.querySelector(".login-info")?.textContent).toContain("signed out");
  });

  it("suppresses auto-redirect when ?local=1 is set", async () => {
    history.replaceState(null, "", "/?local=1");
    const nav = vi.fn();
    await act(async () => {
      root?.render(
        <Login auth={baseAuth({ sso_enabled: true, sso_auto_redirect: true })} onOk={() => {}} navigateTo={nav} />,
      );
    });
    expect(nav).not.toHaveBeenCalled();
  });

  it("auto-redirects when sso_auto_redirect is true without error or logout", async () => {
    history.replaceState(null, "", "/#/usage");
    const nav = vi.fn();
    await act(async () => {
      root?.render(
        <Login auth={baseAuth({ sso_enabled: true, sso_auto_redirect: true })} onOk={() => {}} navigateTo={nav} />,
      );
    });
    expect(nav).toHaveBeenCalledWith("/admin/auth/login?next=%2F%23%2Fusage");
  });

  it("displays 429 rate-limit message on login failure instead of generic wrong password", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response("too many failed login attempts", { status: 429 })));
    await act(async () => {
      root?.render(<Login auth={baseAuth()} onOk={() => {}} />);
    });
    const pwInput = document.querySelector('input[type="password"]') as HTMLInputElement;
    const proto = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value");
    await act(async () => {
      proto?.set?.call(pwInput, "secret");
      pwInput.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const form = document.querySelector("form") as HTMLFormElement;
    await act(async () => {
      form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    });
    expect(document.querySelector(".error")?.textContent).toContain("too many failed login attempts");
  });

  it("strips #pw= from location.hash even when password_enabled is false so it never leaks into ?next=", async () => {
    history.replaceState(null, "", "/#pw=super-secret&tab=usage");
    const replaceSpy = vi.spyOn(history, "replaceState");
    vi.stubGlobal("fetch", vi.fn(async (url: string | URL) => {
      const s = String(url);
      if (s === "/admin/auth/status") {
        return new Response(JSON.stringify({
          authenticated: false,
          password_enabled: false,
          sso_enabled: true,
          sso_provider_name: "Pocket ID",
          sso_auto_redirect: false,
        }), { status: 200 });
      }
      return new Response("not found", { status: 404 });
    }));

    await act(async () => {
      root?.render(<App />);
    });
    expect(location.hash).not.toContain("super-secret");
    expect(location.hash).toContain("tab=usage");
    expect(replaceSpy).toHaveBeenCalledWith(null, "", "/#tab=usage");
    replaceSpy.mockRestore();
  });

  it("strips ?pw= from canonical #/tab?pw= hashes so it never leaks into ?next=", async () => {
    history.replaceState(null, "", "/#/usage?pw=super-secret");
    const replaceSpy = vi.spyOn(history, "replaceState");
    vi.stubGlobal("fetch", vi.fn(async (url: string | URL) => {
      const s = String(url);
      if (s === "/admin/auth/status") {
        return new Response(JSON.stringify({
          authenticated: false,
          password_enabled: false,
          sso_enabled: true,
          sso_provider_name: "Pocket ID",
          sso_auto_redirect: false,
        }), { status: 200 });
      }
      return new Response("not found", { status: 404 });
    }));

    await act(async () => {
      root?.render(<App />);
    });
    expect(location.hash).toBe("#/usage");
    expect(replaceSpy).toHaveBeenCalledWith(null, "", "/#/usage");
    replaceSpy.mockRestore();
  });
});
