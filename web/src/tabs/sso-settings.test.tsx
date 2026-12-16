// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { SettingsTab } from "./SettingsTab";

let cfgResponse: Record<string, unknown> = {};
let putPath: string | undefined;
let putBody: unknown;
let postPath: string | undefined;
let postBody: unknown;
let postErr: Error | null = null;

vi.mock("../api", async (orig) => ({
  ...(await orig<typeof import("../api")>()),
  get: async () => cfgResponse,
  put: async (p: string, body: unknown) => {
    putPath = p;
    putBody = body;
    return { ok: true };
  },
  post: async (p: string, body: unknown) => {
    postPath = p;
    postBody = body;
    if (postErr) throw postErr;
    return {
      ok: true,
      issuer: "https://id.example.com",
      authorization_endpoint: "https://id.example.com/authorize",
      token_endpoint: "https://id.example.com/api/oidc/token",
      jwks_uri: "https://id.example.com/.well-known/jwks.json",
    };
  },
}));

(globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement | undefined;
let root: Root | undefined;

beforeEach(() => {
  cfgResponse = {
    listen: ":8787",
    db_path: "y.db",
    retention_days: 0,
    providers: [],
    routes: [],
    sso: {
      enabled: true,
      provider_name: "Pocket ID",
      issuer_url: "https://id.example.com",
      client_id: "ym-client",
      has_client_secret: true,
      client_secret_from_env: false,
      redirect_url: "",
      callback_url: "http://localhost:8787/admin/auth/callback",
      scopes: [],
      allowed_emails: ["alice@example.com"],
      allowed_groups: [],
      groups_claim: "",
      disable_password_login: false,
      auto_redirect: false,
      trust_proxy: false,
      logout_url: "",
    },
  };
  putPath = undefined;
  putBody = undefined;
  postPath = undefined;
  postBody = undefined;
  postErr = null;
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
});

const setInputValue = (el: HTMLInputElement, val: string) => {
  const proto = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value");
  proto?.set?.call(el, val);
  el.dispatchEvent(new Event("input", { bubbles: true }));
};

describe("SettingsTab SSO card", () => {
  it("gates Save SSO until dirty, tests discovery, clears stale discovery on issuer edit, and omits client_secret unless edited", async () => {
    await act(async () => root?.render(<SettingsTab />));

    const saveBtn = [...document.querySelectorAll("button")].find((b) => (b.textContent ?? "").includes("Save SSO")) as HTMLButtonElement;
    expect(saveBtn).toBeTruthy();
    expect(saveBtn.disabled).toBe(true);

    const testBtn = [...document.querySelectorAll("button")].find((b) => (b.textContent ?? "").includes("Test discovery")) as HTMLButtonElement;
    await act(async () => testBtn.dispatchEvent(new MouseEvent("click", { bubbles: true })));
    expect(postPath).toBe("sso/test");
    expect(postBody).toEqual({ issuer_url: "https://id.example.com" });
    expect(document.body.textContent).toContain("discovered https://id.example.com");

    // Editing issuer URL clears stale discovery banner.
    const issuerInput = document.querySelector("#sso-issuer") as HTMLInputElement;
    await act(async () => setInputValue(issuerInput, "https://id2.example.com"));
    expect(document.body.textContent).not.toContain("discovered https://id.example.com");

    const groupsInput = document.querySelector("#sso-allowed-groups") as HTMLInputElement;
    await act(async () => setInputValue(groupsInput, "admins, devops"));
    const trustProxy = document.querySelector("#sso-trust-proxy") as HTMLInputElement;
    await act(async () => trustProxy.click());
    expect(saveBtn.disabled).toBe(false);

    await act(async () => saveBtn.dispatchEvent(new MouseEvent("click", { bubbles: true })));
    expect(putPath).toBe("sso");
    expect(putBody).toMatchObject({
      enabled: true,
      provider_name: "Pocket ID",
      issuer_url: "https://id2.example.com",
      client_id: "ym-client",
      allowed_emails: ["alice@example.com"],
      allowed_groups: ["admins", "devops"],
      trust_proxy: true,
      clear_client_secret: false,
    });
    expect((putBody as Record<string, unknown>).client_secret).toBeUndefined();
  });

  it("shows discovery error, env secret hint, and disables auto_redirect + disable_password_login when unchecked", async () => {
    (cfgResponse.sso as Record<string, unknown>).client_secret_from_env = true;
    (cfgResponse.sso as Record<string, unknown>).auto_redirect = true;
    postErr = new Error("discovery failed: connection refused");

    await act(async () => root?.render(<SettingsTab />));
    expect(document.body.textContent).toContain("YARDMASTER_SSO_CLIENT_SECRET");

    const testBtn = [...document.querySelectorAll("button")].find((b) => (b.textContent ?? "").includes("Test discovery")) as HTMLButtonElement;
    await act(async () => testBtn.dispatchEvent(new MouseEvent("click", { bubbles: true })));
    expect(document.querySelector(".field-err")?.textContent).toContain("connection refused");

    const enabledBox = document.querySelector("#sso-enabled") as HTMLInputElement;
    const autoRedirBox = document.querySelector("#sso-auto-redirect") as HTMLInputElement;
    const disablePwBox = document.querySelector("#sso-disable-pw") as HTMLInputElement;
    await act(async () => enabledBox.click());
    expect(autoRedirBox.checked).toBe(false);
    expect(autoRedirBox.disabled).toBe(true);
    expect(disablePwBox.checked).toBe(false);
    expect(disablePwBox.disabled).toBe(true);
  });

  it("reloads config through post('reload') so X-Yardmaster-CSRF header is included", async () => {
    await act(async () => root?.render(<SettingsTab />));
    const reloadBtn = [...document.querySelectorAll("button")].find((b) => (b.textContent ?? "").includes("Reload config")) as HTMLButtonElement;
    expect(reloadBtn).toBeTruthy();
    await act(async () => reloadBtn.dispatchEvent(new MouseEvent("click", { bubbles: true })));
    expect(postPath).toBe("reload");
    expect(document.body.textContent).toContain("config reloaded");
  });
});
