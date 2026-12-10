import type { VNode } from "preact";
import { afterEach, expect, it, vi } from "vitest";
import { Cell } from "../components";
import { forgetChat, lastSeen, rememberChat } from "../last-seen";
import { settingsText } from "../text";
import { ChatPage, combineChat } from "./chat";
import { LoadError } from "./common";

// Renders a page by calling it, keeping memoized values and signals between calls in hook order.
const hooks = vi.hoisted(() => {
  const state = {
    slots: [] as unknown[],
    next: 0,
    slot<T>(create: () => T): T {
      const index = state.next++;
      if (!(index in state.slots)) {
        state.slots[index] = create();
      }
      return state.slots[index] as T;
    },
  };
  return state;
});
vi.mock("preact/hooks", async original => ({
  ...await original<typeof import("preact/hooks")>(),
  useMemo: (create: () => unknown) => hooks.slot(create),
  useEffect: () => {},
  useContext: () => 0,
}));
vi.mock("@preact/signals", async original => {
  const signals = await original<typeof import("@preact/signals")>();
  return { ...signals, useSignal: (value: unknown) => hooks.slot(() => signals.signal(value)) };
});

function renderChat(chatID: number) {
  hooks.next = 0;
  return ChatPage({ chatID }) as VNode;
}

function findAll(node: unknown, type: unknown): VNode<Record<string, unknown>>[] {
  if (Array.isArray(node)) {
    return node.flatMap(child => findAll(child, type));
  }
  if (node === null || typeof node !== "object" || !("type" in node)) {
    return [];
  }
  const vnode = node as VNode<Record<string, unknown>>;
  return [...(vnode.type === type ? [vnode] : []), ...findAll(vnode.props.children, type)];
}

afterEach(() => {
  vi.unstubAllGlobals();
  hooks.slots = [];
  forgetChat(1);
});

const detail = { id: 1, title: "Group", state: "active" as const, guard_assigned: true, summaries: [] };
const settings = { schema_version: 1, specs: [] };
const forbidden = { ok: false, status: 403, code: "forbidden", message: "Access denied." } as const;
const notAdmin = { ok: false, status: 403, code: "bot_not_admin", message: "The bot is not an admin." } as const;
const busy = { ok: false, status: 503, code: "busy", message: "The server is busy. Try again later." } as const;
const network = { ok: false, status: 0, code: "network", message: "Could not connect." } as const;

it("joins the detail and the settings", () => {
  expect(combineChat({ ok: true, status: 200, data: detail }, { ok: true, status: 200, data: settings }))
    .toEqual({ ok: true, status: 200, data: { detail, settings } });
});

it.each([
  ["busy detail", busy, forbidden],
  ["detail on no network", network, forbidden],
  ["busy settings", forbidden, busy],
] as const)("reports lost access over %s", (_name, detailResult, settingsResult) => {
  expect(combineChat(detailResult, settingsResult)).toBe(forbidden);
});

it.each([
  ["busy detail", busy, notAdmin],
  ["busy settings", notAdmin, busy],
] as const)("reports any 403 over %s", (_name, detailResult, settingsResult) => {
  expect(combineChat(detailResult, settingsResult)).toBe(notAdmin);
});

it("reports lost access over another 403", () => {
  expect(combineChat(notAdmin, forbidden)).toBe(forbidden);
});

it("reports the detail failure first when neither is forbidden", () => {
  expect(combineChat(busy, network)).toBe(busy);
  expect(combineChat({ ok: true, status: 200, data: detail }, network)).toBe(network);
});

it.each([
  ["detail", "/api/v1/chats/1"],
  ["settings", "/api/v1/chats/1/settings"],
])("keeps the last group page locked and then drops it when the %s check fails", async (_name, failing) => {
  const spec = { feature: "guard", title: "Guard", groups: [], fields: [], values: {}, etag: "\"e1\"" };
  rememberChat(1, { detail, settings: { schema_version: 1, specs: [spec] } });
  vi.stubGlobal("fetch", vi.fn(async (path: string) => path === failing
    ? new Response(JSON.stringify({ error: busy }), { status: 503 })
    : new Response(JSON.stringify(path.endsWith("/settings") ? settings : detail), { status: 200 })));

  const cells = findAll(renderChat(1), Cell);
  const locked = cells.filter(cell => cell.props.title === spec.title || cell.props.title === settingsText().purgeChat);
  expect(locked).toHaveLength(2);
  expect(locked.every(cell => cell.props.disabled === true)).toBe(true);

  await vi.waitFor(() => expect(findAll(renderChat(1), LoadError)).toHaveLength(1));
  expect(findAll(renderChat(1), LoadError)[0]!.props.message).toBe(busy.message);
  expect(findAll(renderChat(1), Cell)).toHaveLength(0);
  expect(lastSeen(1)).toBeUndefined();
});

it("unlocks the last group page once both checks succeed", async () => {
  const spec = { feature: "guard", title: "Guard", groups: [], fields: [], values: {}, etag: "\"e1\"" };
  const fresh = { schema_version: 1, specs: [spec] };
  rememberChat(1, { detail, settings: fresh });
  vi.stubGlobal("fetch", vi.fn(async (path: string) =>
    new Response(JSON.stringify(path.endsWith("/settings") ? fresh : detail), { status: 200 })));

  const entries = () => findAll(renderChat(1), Cell)
    .filter(cell => cell.props.title === spec.title || cell.props.title === settingsText().purgeChat);
  expect(entries()).toHaveLength(2);
  expect(entries().every(cell => cell.props.disabled === true)).toBe(true);

  await vi.waitFor(() => expect(entries().every(cell => cell.props.disabled === false)).toBe(true));
  expect(entries()).toHaveLength(2);
  expect(lastSeen(1)).toEqual({ detail, settings: fresh });
});
