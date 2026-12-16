// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Playground } from "./Playground";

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
});

describe("Playground OAuth accounts", () => {
  it("indexes only enabled accounts", () => {
    act(() => root.render(<Playground
      targets={[{
        provider: "openai-codex",
        models: ["gpt-5.6-luna"],
        connections: [],
        accounts: [
          { name: "disabled", disabled: true },
          { name: "ready", disabled: false },
        ],
      }]}
      model="gpt-5.6-luna"
      onModel={() => {}}
    />));

    const options = [...host.querySelectorAll<HTMLSelectElement>("#pg-key option")];
    expect(options.map((o) => [o.value, o.textContent])).toEqual([["0", "ready …"]]);
  });

  it("supports stopping an in-flight probe and clearing the thread", async () => {
    let seenSignal: AbortSignal | null | undefined;
    vi.stubGlobal("fetch", vi.fn((_url: string, init?: RequestInit) => {
      seenSignal = init?.signal;
      return new Promise<Response>((_res, rej) => {
        init?.signal?.addEventListener("abort", () => {
          const err = new Error("aborted");
          err.name = "AbortError";
          rej(err);
        });
      });
    }));

    act(() => root.render(<Playground
      targets={[{
        provider: "zai",
        models: ["glm-5.3"],
        connections: [{ label: "k1", suffix: "1234" }],
      }]}
      model="glm-5.3"
      onModel={() => {}}
    />));

    const ta = host.querySelector("textarea")!;
    const proto = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value");
    await act(async () => {
      proto?.set?.call(ta, "hello");
      ta.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await act(async () => {
      host.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    });

    const stopBtn = [...host.querySelectorAll("button")].find((b) => b.textContent === "Stop") as HTMLButtonElement;
    expect(stopBtn).toBeTruthy();
    await act(async () => {
      stopBtn.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    });
    expect(seenSignal?.aborted).toBe(true);
    expect(host.querySelector(".form-error")).toBeNull();

    const clearBtn = [...host.querySelectorAll("button")].find((b) => b.textContent === "Clear") as HTMLButtonElement;
    expect(clearBtn.disabled).toBe(false);
    await act(async () => { clearBtn.dispatchEvent(new MouseEvent("click", { bubbles: true })); });
    expect(clearBtn.disabled).toBe(true);
    vi.unstubAllGlobals();
  });
});