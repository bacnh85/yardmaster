// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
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
});