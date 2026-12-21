import type { VNode } from "preact";
import { afterEach, expect, it, vi } from "vitest";
import { tg } from "../../shared/tg";
import { Cell } from "../components";
import { settingsText } from "../text";
import { ChatPage, combineChat } from "./chat";
import { LoadError } from "./common";

// Renders a page by calling it, keeping memoized values and signals between calls in hook order; effects run once, as on mount.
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
  useRef: (current: unknown) => hooks.slot(() => ({ current })),
  useEffect: (effect: () => unknown) => void hooks.slot(effect),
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
  vi.restoreAllMocks();
  hooks.slots = [];
});

const detail = {
  id: 1, title: "Group", state: "active" as const, guard_assigned: true, summaries: [],
  blocked_total: 1204, blocked_today: 8, verifying: 0,
};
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
])("shows the error page when the %s request fails", async (_name, failing) => {
  vi.stubGlobal("fetch", vi.fn(async (path: string) => {
    if (path === failing) {
      return Response.json({ error: busy }, { status: 503 });
    }
    if (path.endsWith("/members")) {
      return Response.json({ count: 40 });
    }
    return Response.json(path.endsWith("/settings") ? settings : detail);
  }));

  expect(findAll(renderChat(1), Cell)).toHaveLength(0);
  await vi.waitFor(() => expect(findAll(renderChat(1), LoadError)).toHaveLength(1));
  expect(findAll(renderChat(1), LoadError)[0]!.props.message).toBe(busy.message);
  expect(findAll(renderChat(1), Cell)).toHaveLength(0);
});

it("shows the settings before the member count arrives", async () => {
  const spec = { feature: "guard", title: "Guard", groups: [], fields: [], values: {}, etag: "\"e1\"" };
  let finish!: (response: Response) => void;
  const pending = new Promise<Response>(resolve => { finish = resolve; });
  vi.stubGlobal("fetch", vi.fn(async (path: string) => {
    if (path.endsWith("/members")) {
      return pending;
    }
    return Response.json(path.endsWith("/settings") ? { schema_version: 1, specs: [spec] } : detail);
  }));

  const entries = () => findAll(renderChat(1), Cell)
    .filter(cell => cell.props.title === spec.title || cell.props.title === settingsText().purgeChat);
  expect(entries()).toHaveLength(0);
  await vi.waitFor(() => expect(entries()).toHaveLength(2));
  expect(entries().every(cell => !cell.props.disabled)).toBe(true);
  expect(counts()).toEqual(["–", "1,204", "8"]);
  finish(Response.json({ count: 0 }));
  await vi.waitFor(() => expect(counts()).toEqual(["0", "1,204", "8"]));
});

function counts() {
  return findAll(renderChat(1), "dd").map(node => node.props.children);
}

it.each([
  ["a server error", () => new Response(JSON.stringify({ error: busy }), { status: 503 })],
  ["no network", () => { throw new TypeError("Failed to fetch"); }],
] as const)("refreshes the group when the app returns and keeps it on %s", async (_name, failure) => {
  let activated = () => {};
  vi.spyOn(tg, "onActivated").mockImplementation(listener => {
    activated = listener;
    return () => {};
  });
  let group = detail;
  let count = 4878;
  let failing = false;
  const fetch = vi.fn(async (path: string) => {
    if (path.endsWith("/settings")) {
      return new Response(JSON.stringify(settings), { status: 200 });
    }
    return failing ? failure() : Response.json(path.endsWith("/members") ? { count } : group);
  });
  vi.stubGlobal("fetch", fetch);
  const detailCalls = () => fetch.mock.calls.filter(([path]) => path === "/api/v1/chats/1").length;
  const shownTitle = () => findAll(renderChat(1), "h1")[0]?.props.children;

  await vi.waitFor(() => expect(shownTitle()).toBe(detail.title));
  expect(detailCalls()).toBe(1);

  group = { ...detail, title: "Renamed", blocked_total: 1205, blocked_today: 9 };
  count = 4879;
  activated();
  expect(detailCalls()).toBe(2);
  expect(counts()).toEqual(["4,878", "1,204", "8"]);
  await vi.waitFor(() => expect(shownTitle()).toBe("Renamed"));
  expect(counts()).toEqual(["4,879", "1,205", "9"]);

  failing = true;
  activated();
  expect(detailCalls()).toBe(3);
  await vi.waitFor(() => expect(counts()).toEqual(["–", "1,205", "9"]));
  expect(findAll(renderChat(1), LoadError)).toHaveLength(0);
  expect(shownTitle()).toBe("Renamed");
});

it("shows the applicants in verification on the join requests entry", async () => {
  const applications = () => findAll(renderChat(1), Cell).find(cell => cell.props.title === settingsText().applications);
  const text = settingsText();
  const kept = { schema_version: 1, specs: [{ feature: "guard", title: "Guard", groups: [], fields: [], values: { history_days: "30" }, etag: "\"e1\"" }] };
  for (const [verifying, days, subtitle] of [
    [2, settings, text.verifying(2)],
    [2, kept, `${text.verifying(2)} · ${text.keptDays(30)}`],
    [0, kept, text.keptDays(30)],
    [0, settings, undefined],
  ] as const) {
    hooks.slots = [];
    vi.stubGlobal("fetch", vi.fn(async (path: string) =>
      Response.json(path.endsWith("/settings") ? days : path.endsWith("/members") ? { count: 0 } : { ...detail, verifying })));
    await vi.waitFor(() => expect(applications()).toBeDefined());
    expect(applications()!.props.subtitle).toBe(subtitle);
  }
});
