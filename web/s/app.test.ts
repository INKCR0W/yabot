import type { VNode } from "preact";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { tg } from "../shared/tg";
import { App } from "./app";
import { initialPages } from "./nav";
import { policy } from "./privacy-text";
import { EntryContext, resetStack } from "./store";

// Renders by calling components, so hooks that need a mounted component are stubbed.
vi.mock("preact/hooks", async original => ({
  ...await original<typeof import("preact/hooks")>(),
  useEffect: () => {},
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
afterEach(() => vi.unstubAllGlobals());

it("shows the English policy on the public privacy page", () => {
  vi.stubGlobal("navigator", { language: "en-US" });
  const text = openPublicPrivacy();
  expect(text).toContain(policy.en.title);
  expect(text).toContain(policy.en.scope.body);
});

it("shows the Chinese policy when the browser language is Chinese", () => {
  vi.stubGlobal("navigator", { language: "zh-CN" });
  const text = openPublicPrivacy();
  expect(text).toContain(policy.zh.title);
  expect(text).toContain(policy.zh.scope.body);
  expect(text).not.toContain(policy.en.title);
});
