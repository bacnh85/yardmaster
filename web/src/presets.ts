/** Provider registry: known API-key providers, shown as cards even when unconfigured.
 *  A registry provider maps to one or more config providers (Zen needs one per wire). */
export interface RegistryEntry {
  name: string;      // config provider name to create, e.g. "opencode-go"
  wire: "openai" | "anthropic" | "responses" | "classifier" | "gemini";
  base_url: string;
  session?: string;
  family: string;    // chat | anthropic | responses | classifier — which catalog models this entry serves
  familyLabel: string;
  defaults?: Record<string, unknown>; // merged into the create POST (provider tricks: cache injection, fast mode, …)
}

export interface RegistryProvider {
  id: string;        // preset id stored on config providers
  title: string;     // display name, includes short code
  desc: string;
  code: string;      // short code: monogram + connection label prefix (e.g. "OCG")
  prefix: string;    // routing prefix; models exposed to agents as "prefix/model"
  plans?: boolean;   // catalog supports plan-tier filtering (cmdPlan / olPlan)
  planOf?: (id: string) => CmdPlan; // plan classifier; defaults to cmdPlan when plans is set
  // authMode tells the detail page which connection form to render: an API-key
  // form (default) or the Codex device-code sign-in. Credentials for the two
  // OpenAI routes are distinct on purpose — a ChatGPT subscription bearer must
  // never be pasted into a platform API-key field (and vice versa).
  authMode?: "key" | "codex";
  entries: RegistryEntry[];
}

export const REGISTRY: RegistryProvider[] = [
  {
    id: "opencode-go", title: "OpenCode Go (OCG)", code: "OCG", prefix: "ocg",
    desc: "OpenCode's model gateway — Claude, GPT/Grok, DeepSeek, GLM, Kimi, Qwen + free models",
    entries: [
      { name: "opencode-go", wire: "openai", base_url: "https://opencode.ai/zen/go/v1", session: "opencode", family: "chat", familyLabel: "DeepSeek · GLM · Kimi · MiniMax · free" },
      { name: "opencode-go-claude", wire: "anthropic", base_url: "https://opencode.ai/zen/go/v1", session: "opencode", family: "anthropic", familyLabel: "Claude · Qwen" },
      { name: "opencode-go-gpt", wire: "responses", base_url: "https://opencode.ai/zen/go/v1", session: "opencode", family: "responses", familyLabel: "GPT · Grok" },
    ],
  },
  {
    id: "deepseek", title: "DeepSeek (DS)", code: "DS", prefix: "ds",
    desc: "DeepSeek API — deepseek-flash / deepseek-v4-pro, 1M context, all three wires",
    entries: [
      { name: "deepseek", wire: "openai", base_url: "https://api.deepseek.com", family: "chat", familyLabel: "DeepSeek V4" },
      { name: "deepseek-claude", wire: "anthropic", base_url: "https://api.deepseek.com/anthropic", family: "anthropic", familyLabel: "DeepSeek (Claude wire)" },
      { name: "deepseek-gpt", wire: "responses", base_url: "https://api.deepseek.com", family: "responses", familyLabel: "DeepSeek (Responses wire)" },
    ],
  },
  {
    id: "zai", title: "Z.AI (GLM Coding Plan)", code: "ZAI", prefix: "zai",
    desc: "GLM-5.3 / GLM-5.3-Flash via the Anthropic wire — cache-control injection, fast mode, ZCode signing (0.67 campaign coefficient), 5h/weekly credit windows",
    entries: [
      {
        name: "zai", wire: "anthropic", base_url: "https://api.z.ai/api/anthropic", family: "anthropic", familyLabel: "GLM",
        // the coding-plan quota levers, applied on one-click create
        defaults: {
          models: ["glm-5.3", "glm-5.3-flash"],
          dispatch_interval_ms: 1000,           // zai 429/1302 request-rate protection
          dispatch_burst: 3,                    // parallel fan-out dispatches immediately, sustained still 1/s
          adaptive_thinking: true,              // thinking:{type:adaptive} + output_config.effort
          inject_cache_control: true,           // ephemeral markers: cached input costs 1.7 vs 6.9 credits/10k
          zcode_signing: true,                  // ZCode parity (Client-Signing V4); fail-open when gate off
          extra_headers: { "anthropic-beta": "fast-mode-2026-02-01" },
          body_overrides: { speed: "fast" },    // fast serving tier (63 vs 39 tok/s live)
        },
      },
    ],
  },
  {
    id: "zai-start", title: "Z.AI Start-Plan (free trial tokens)", code: "ZAIS", prefix: "zai-start",
    desc: "Start-plan trial gateway (zcode.z.ai) — a free ~100M-token daily bucket (resets daily, local time), spent FIRST; flash models have been steady in testing, frontier models hit intermittent concurrency caps. No cache discount (flat 1:1 tokens). Pair in a combo with the coding plan for auto-failover, or use standalone",
    entries: [
      {
        name: "zai-start", wire: "anthropic", base_url: "https://zcode.z.ai/api/v1/zcode-plan/anthropic", family: "anthropic", familyLabel: "GLM (start-plan)",
        defaults: {
          start_plan: true,                     // Bearer-JWT auth (OAuth login button), no client signing
          inject_cache_control: true,           // system blocks carry ephemeral markers; cached input stays cheap
          // Pinned coding-plan catalog (ZCode desktop 3.11.2 ground truth — no upstream
          // discovery endpoint exists). Trials serve glm-5.3-flash; the rest ride the
          // same gateway for coding-plan traffic pointed at this entry.
          models: ["glm-5.3-flash", "glm-5.3", "glm-5.2", "glm-5.1", "glm-5", "glm-5-turbo", "glm-5v-turbo", "glm-4.7", "glm-4.6", "glm-4.6v", "glm-4.5-air"],
        },
      },
    ],
  },
  {
    id: "cmdcode", title: "Command Code (CC)", code: "CC", prefix: "cmd", plans: true, planOf: cmdPlan,
    desc: "Command Code Provider API — 50+ open models on GOAT, Claude/GPT/Gemini on Pro/Max",
    entries: [
      { name: "cmdcode", wire: "openai", base_url: "https://api.commandcode.ai/provider/v1", family: "chat", familyLabel: "Open models (GOAT+)" },
      { name: "cmdcode-claude", wire: "anthropic", base_url: "https://api.commandcode.ai/provider/v1", family: "anthropic", familyLabel: "Claude (Pro/Max)" },
      // Jev (decision model, GOAT+): not in cmdcode's /models catalog — verified
      // live; the curated list is required. Same /systemone surface as typesafe.
      { name: "cmdcode-classifier", wire: "classifier", base_url: "https://api.commandcode.ai/provider/v1", family: "classifier", familyLabel: "Jev · decision model (GOAT+)", defaults: { models: ["typesafe/jev"] } },
    ],
  },
  {
    id: "openrouter", title: "OpenRouter (OR)", code: "OR", prefix: "or",
    desc: "457 models across 60+ vendors on one OpenAI-compatible endpoint — live pricing, prepaid credits, :free tier. Jev (System One decisions) rides the classifier entry.",
    entries: [
      { name: "openrouter", wire: "openai", base_url: "https://openrouter.ai/api/v1", family: "chat", familyLabel: "All vendors · chat completions · :free tier" },
      { name: "openrouter-classifier", wire: "classifier", base_url: "https://openrouter.ai/api/v1", family: "classifier", familyLabel: "TypeSafe Jev · System One decisions", defaults: { models: ["typesafe/jev-1.13", "~typesafe/jev-latest"] } },
    ],
  },
  {
    id: "typesafe", title: "TypeSafe (TS)", code: "TS", prefix: "jev",
    desc: "TypeSafe System One decision models direct — Jev answers Choice/Noul/Score questions with probabilities; $0.042/Mtok input, output free",
    entries: [
      { name: "typesafe", wire: "classifier", base_url: "https://api.typesafe.ai/v1", family: "classifier", familyLabel: "Jev · decision model", defaults: { models: ["jev-latest", "jev-1.13.0"] } },
    ],
  },
  {
    id: "ollama", title: "Ollama Cloud (OL)", code: "OL", prefix: "ol", plans: true, planOf: olPlan,
    desc: "Open models on Ollama's cloud — GLM, DeepSeek, Kimi, MiniMax, gpt-oss; per-token credits, no subscription lock-in",
    entries: [
      { name: "ollama", wire: "openai", base_url: "https://ollama.com/v1", family: "chat", familyLabel: "GLM · DeepSeek · Kimi · MiniMax · gpt-oss" },
    ],
  },
  {
    id: "nvidia", title: "Nvidia NIM (NV)", code: "NV", prefix: "nv",
    desc: "Nvidia NIM open-model gateway — Nemotron, Llama, GLM, Kimi, DeepSeek + free tier; most catalog models cost $0",
    entries: [
      { name: "nvidia", wire: "openai", base_url: "https://integrate.api.nvidia.com/v1", family: "chat", familyLabel: "Nemotron · Llama · GLM · Kimi · DeepSeek · free tier" },
    ],
  },
  {
    id: "qwen", title: "Qwen Code (QW)", code: "QW", prefix: "qw",
    desc: "Qwen subscription via the Qwen Code CLI OAuth login — bearer on the openai wire, qwen3-coder/max",
    entries: [
      { name: "qwen", wire: "openai", base_url: "https://dashscope.aliyuncs.com/compatible-mode/v1", family: "chat", familyLabel: "Qwen3 coder · max · plus", defaults: { models: ["qwen3-coder-plus", "qwen3-max"] } },
    ],
  },
  {
    id: "copilot", title: "GitHub Copilot (CP)", code: "CP", prefix: "cp",
    desc: "Copilot subscription via a GitHub token — one entry per wire over api.githubcopilot.com (Claude rides the anthropic shim); import the token with `yardmaster oauth import copilot`",
    entries: [
      { name: "copilot", wire: "openai", base_url: "https://api.githubcopilot.com", family: "chat", familyLabel: "GPT · open models · chat completions" },
      { name: "copilot-claude", wire: "anthropic", base_url: "https://api.githubcopilot.com", family: "anthropic", familyLabel: "Claude (anthropic shim)" },
      { name: "copilot-gpt", wire: "responses", base_url: "https://api.githubcopilot.com", family: "responses", familyLabel: "GPT (Responses wire)" },
    ],
  },
  {
    id: "openai", title: "OpenAI API (OA)", code: "OA", prefix: "oa",
    desc: "OpenAI platform API key on the Responses wire — pay-as-you-go gpt-5.x / o-series, per-token billing and cached-input pricing",
    entries: [
      {
        name: "openai", wire: "responses", base_url: "https://api.openai.com/v1", family: "responses", familyLabel: "GPT · o-series (Responses wire)",
        // Curated to chat/Responses family only: the endpoint also serves
        // embeddings/audio/image models this wire cannot answer.
        // Each id verified against a live project key (2026-11-20): gpt-5.5 and
        // o4-mini are NOT offered to every project ("does not have access to
        // model"), so they are gone; gpt-5-search-api is chat-only upstream and
        // 404s on the Responses wire, so it is excluded too. Live discovery
        // still surfaces the rest of the account's catalog above.
        defaults: {
          models: [
            "gpt-6.1-terra", "gpt-6.1-sol", "gpt-6-astra", "gpt-6-sol", "gpt-6-luna",
            "gpt-6.2-sol", "gpt-6.2-astra",
            "gpt-5.6-terra", "gpt-5.6-sol", "gpt-5.6-luna", "gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano", "gpt-5.4-pro",
            "gpt-5.3-codex", "gpt-5.2", "gpt-5.1", "gpt-5", "gpt-5-mini", "gpt-5-nano",
            "gpt-5.2-pro", "gpt-5-pro", "o3",
          ],
        },
      },
    ],
  },
  {
    id: "openai-codex", title: "OpenAI Codex (OCX)", code: "OCX", prefix: "ocx", authMode: "codex",
    desc: "ChatGPT Plus/Pro subscription — sign in with a device code on the dashboard; Codex Responses backend, curated GPT catalog, no per-token billing",
    entries: [
      {
        name: "openai-codex", wire: "responses", base_url: "https://chatgpt.com/backend-api/codex", family: "responses", familyLabel: "GPT (ChatGPT subscription)",
        // Live discovery (GET /codex/models with the account's bearer) supplies
        // the real list; this is the offline/expired-token fallback.
        // Keep in sync with CodexModels in internal/server/openai_codex_login.go.
        defaults: {
          models: ["gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-terra", "gpt-6.1-sol", "gpt-6-astra", "gpt-6-luna", "gpt-6-sol", "gpt-5.6-luna", "gpt-5.6-sol", "gpt-5.6-terra"],
        },
      },
    ],
  },
];

// Command Code plan tiers, by live catalog id (api.commandcode.ai/provider/v1/models,
// lowercase; verified 2026-09-20). Ids CommandCode adds later fall to "" —
// shown only under the "all" filter and never swept by plan expose-alls until
// filed into the right list here.
const CC_GOAT = [
  "z-ai/glm-5.3-flash", "z-ai/glm-5.3-flashx", "zai-org/glm-5.3", "zai-org/glm-5.2",
  "zai-org/glm-5.2-fast", "zai-org/glm-5.1", "zai-org/glm-5",
  "deepseek/deepseek-v4-pro", "deepseek/deepseek-v4-flash", "deepseek/deepseek-v4-flash-vision-exp",
  "deepseek/deepseek-v4-flash-fast", "deepseek/deepseek-v4.1-flash",
  "moonshotai/kimi-k3", "moonshotai/kimi-k2.7-code", "moonshotai/kimi-k2.7-code-highspeed",
  "moonshotai/kimi-k2.6", "moonshotai/kimi-k2.5",
  "minimaxai/minimax-m3", "minimaxai/minimax-m2.7", "minimaxai/minimax-m2.5",
  "xiaomi/mimo-v2.5", "xiaomi/mimo-v2.5-pro",
  "qwen/qwen3.8-omni-flash", "qwen/qwen3.8-max-0902", "qwen/qwen3.8-max", "qwen/qwen3.8-27b",
  "qwen/qwen3.8-flash", "qwen/qwen3.7-max", "qwen/qwen3.7-plus", "qwen/qwen3.7-flash",
  "qwen/qwen3.6-max-preview", "qwen/qwen3.6-plus",
  "meituan/longcat-2.0", "stepfun/step-3.7-flash", "stepfun/step-3.5-flash",
  "tencent/hy3-paid", "tencent/hy4-preview",
  "google/gemini-3.8-flash", "google/gemini-3.7-flash",
  "nvidia/nemotron-3-ultra-550b-a55b",
  "thinkingmachines/inkling", "thinkingmachines/inkling-small",
  "poolside/laguna-s-2.1-free", "inclusionai/ling-3.0-flash-sante:free",
  "meta/muse-spark-1.2", "meta/muse-spark-1.2-contributor", "meta/muse-spark-1.3", "meta/muse-spark-1.3-contributor",
  "xai/grok-4.5", "xai/grok-4.6", "gpt-5.6-sol", "gpt-5.6-luna",
];
const CC_PRO = [
  "claude-sonnet-5", "claude-sonnet-4-6", "claude-haiku-4-5-20251001",
  "gpt-5.6-terra", "gpt-5.5", "gpt-5.4", "gpt-5.4-mini", "gpt-5.3-codex",
  "google/gemini-3.6-flash", "google/gemini-3.5-flash", "google/gemini-3.5-flash-lite", "google/gemini-3.1-flash-lite",
  "meta/muse-spark-1.1",
];
const CC_MAX = [
  "claude-fable-5", "claude-fable-5-1", "claude-opus-5", "claude-opus-4-8", "claude-opus-4-7", "sakana/fugu-ultra",
];

export type CmdPlan = "goat" | "pro" | "max" | "free" | ""; // "" = new/unclassified

/** Plan-name ladders per plan-capable preset, low→high. "free" exists because
 *  Ollama's ladder is its own (Free < Pro < Max; Team has Pro-level access). */
const PLAN_LADDERS: Record<string, readonly CmdPlan[]> = {
  cmdcode: ["goat", "pro", "max"],
  ollama: ["free", "pro", "max"],
};

/** Plan names a preset's filters/pickers offer, low→high (default: CommandCode's). */
export const planLadder = (presetId: string): readonly CmdPlan[] =>
  PLAN_LADDERS[presetId] ?? ["goat", "pro", "max"];

/** Map a stored subscription onto a preset's ladder: tier-0 names are
 *  interchangeable across ladders (legacy goat on Ollama = free), anything
 *  else the ladder doesn't know is uncapped. */
export const normPlan = (presetId: string, sub: string): CmdPlan => {
  const ladder = planLadder(presetId);
  if (ladder.includes(sub as CmdPlan)) return sub as CmdPlan;
  if (sub === "goat" || sub === "free") return ladder[0];
  return "";
};

/** Plan tier for a CommandCode catalog id (case-insensitive). */
export function cmdPlan(id: string): CmdPlan {
  const k = id.toLowerCase();
  if (CC_MAX.includes(k)) return "max";
  if (CC_PRO.includes(k)) return "pro";
  if (CC_GOAT.includes(k)) return "goat";
  return "";
}

// Ollama Cloud Free-tier models (ollama.com/settings → Included usage,
// live-verified 2026-09-23: paid models 402 with "not included in your free
// usage"; Pro/Max/Team unlock every model). Ids Ollama adds later fall to ""
// — shown only under the "all" filter, never swept by plan expose-alls until
// filed into the right list here.
const OL_FREE = [
  "gemma4:31b", "gpt-oss:20b", "gpt-oss:120b",
  "nemotron-3-nano:30b", "nemotron-3-super", "nemotron-3-ultra",
];

/** Plan tier for an Ollama Cloud catalog id, on Ollama's own ladder. */
export function olPlan(id: string): CmdPlan {
  return OL_FREE.includes(id.toLowerCase()) ? "free" : "pro";
}

/** Find a config provider's registry entry: by preset id, else by exact name (legacy configs). */
export function registryFor(p: { preset: string; name: string }): RegistryProvider | undefined {
  if (p.preset) {
    const byPreset = REGISTRY.find((r) => r.id === p.preset);
    if (byPreset) return byPreset;
    // unknown preset id (removed/renamed) — fall through to name matching
  }
  return REGISTRY.find((r) => r.entries.some((e) => e.name === p.name));
}

/** The registry entry a config provider implements (wire family disambiguates groups). */
export function entryFor(r: RegistryProvider, p: { preset: string; name: string; wire: string }): RegistryEntry | undefined {
  const byName = r.entries.find((e) => e.name === p.name);
  if (byName) return byName;
  return r.entries.find((e) => e.wire === p.wire);
}

/** Which catalog family a provider wire serves (preselects filters). */
export const wireFamily = (wire: string): string =>
  wire === "anthropic" ? "anthropic" : wire === "responses" ? "responses" : wire === "classifier" ? "classifier" : wire === "gemini" ? "gemini" : "chat";

/** Form fields a registry entry fills (legacy single-entry helper, still used by custom form). */
export const presetToForm = (e: RegistryEntry) => ({
  name: e.name,
  wire: e.wire,
  base_url: e.base_url,
  session: e.session ?? "",
});
