import type { VNode } from "preact";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { tg } from "../shared/tg";
import { App } from "./app";
import { initialPages } from "./nav";
import { policy } from "./privacy-text";
import { EntryContext, expired, resetStack } from "./store";
import { settingsText } from "./text";

// Renders by calling components, so hooks that need a mounted component are stubbed.
vi.mock("preact/hooks", async original => ({
  ...await original<typeof import("preact/hooks")>(),
  useEffect: () => {},
  useMemo: (create: () => unknown) => create(),
  useRef: (current: unknown) => ({ current }),
}));
vi.mock("@preact/signals", async original => ({
  ...await original<typeof import("@preact/signals")>(),
  useSignalEffect: () => {},
}));

function textOf(node: unknown): string {
  if (Array.isArray(node)) {
    return node.map(textOf).join("");
  }
  if (typeof node === "string" || typeof node === "number") {
    return String(node);
  }
  if (node === null || typeof node !== "object" || !("type" in node)) {
    return "";
  }
  const vnode = node as VNode<Record<string, unknown>>;
  if (typeof vnode.type === "function" && vnode.type !== EntryContext.Provider) {
    return textOf((vnode.type as (props: unknown) => unknown)(vnode.props));
  }
  return textOf(vnode.props.children);
}

function openPublicPrivacy() {
  resetStack(initialPages("/s/privacy", tg.startParam()));
  return textOf(App());
}

beforeEach(() => {
  // Outside Telegram the official script still creates WebApp, but without initData.
  vi.stubGlobal("window", { Telegram: { WebApp: { initData: "", initDataUnsafe: {} } }, scrollTo: () => {} });
});
afterEach(() => {
  vi.unstubAllGlobals();
  vi.unstubAllEnvs();
});

// Every text fragment the page must render; links contribute their label, not the URL.
function policyStrings(node: unknown): string[] {
  if (typeof node === "string") {
    return node.trim() === "" ? [] : [node];
  }
  if (Array.isArray(node)) {
    return node.flatMap(policyStrings);
  }
  if (node !== null && typeof node === "object") {
    return Object.entries(node).flatMap(([key, value]) => key === "url" ? [] : policyStrings(value));
  }
  return [];
}

it("shows the whole English policy on the public privacy page", () => {
  vi.stubGlobal("navigator", { language: "en-US" });
  const text = openPublicPrivacy();
  for (const part of policyStrings(policy.en)) {
    expect(text).toContain(part);
  }
});

it("shows the whole Chinese policy when the browser language is Chinese", () => {
  vi.stubGlobal("navigator", { language: "zh-CN" });
  const text = openPublicPrivacy();
  for (const part of policyStrings(policy.zh)) {
    expect(text).toContain(part);
  }
  expect(text).not.toContain(policy.en.title);
});

it.each(["zh", "en"] as const)("links to Cloudflare's policies and the repository issues in %s", (lang) => {
  const parts = policy[lang].sections.flatMap(section => section.paragraphs.flat());
  expect(parts.flatMap(part => typeof part === "object" && "url" in part ? [part.url] : [])).toEqual([
    "https://www.cloudflare.com/privacypolicy/",
    "https://www.cloudflare.com/turnstile-privacy-policy/",
    "https://github.com/a0love/yabot/issues",
  ]);
});

it.each(["zh", "en"] as const)("names the pages and buttons that delete data as the settings do in %s", (lang) => {
  const text = policyStrings(policy[lang]).join("");
  const { myData, deleteMyData, purgeChat } = settingsText(lang);
  for (const name of [myData, deleteMyData, purgeChat]) {
    expect(text).toContain(`“${name}”`);
  }
});

it("starts on the public privacy page without loading chats that would expire the session", async () => {
  vi.stubGlobal("navigator", { language: "en-US" });
  vi.stubEnv("DEV", false);
  vi.stubGlobal("location", { pathname: "/s/privacy", search: "" });
  vi.stubGlobal("document", { documentElement: { setAttribute: () => {} }, getElementById: () => null });
  const unauthorized = { error: { code: "unauthorized", message: "unauthorized" } };
  const fetch = vi.fn(async () => new Response(JSON.stringify(unauthorized), { status: 401 }));
  vi.stubGlobal("fetch", fetch);

  await import("./main");
  await new Promise(resolve => setTimeout(resolve, 0));

  expect(fetch).not.toHaveBeenCalled();
  expect(expired.value).toBe(false);
  expect(textOf(App())).toContain(policy.en.title);
});
