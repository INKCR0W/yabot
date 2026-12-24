import type { VNode } from "preact";
import { afterEach, expect, it, vi } from "vitest";
import { tg } from "../../shared/tg";
import { Cell, FullPage, Section } from "../components";
import { resetStack, stack } from "../store";
import { settingsText } from "../text";
import { ChatPage, combineChat } from "./chat";
import { LoadError } from "./common";
import { ChatSection, HomePage } from "./home";

// Renders a page by calling it, keeping memoized values and signals between calls in hook order; effects run once, as on mount.
const hooks = vi.hoisted(() => {
  const state = {
    slots: [] as unknown[],
    next: 0,
    // The stack entry the page belongs to.
    origin: 0,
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
  useContext: () => hooks.origin,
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
  hooks.origin = 0;
});

const settled = () => new Promise(resolve => setTimeout(resolve, 0));
const detail = {
  id: 1, title: "Group", state: "active" as const, guard_assigned: true, summaries: [],
  blocked_total: 1204, blocked_today: 8, verifying: 0,
  role: "owner" as const,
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

it("gives a manager the detail without the settings", () => {
  const data = { ...detail, role: "manager" as const };
  for (const result of [forbidden, busy]) {
    expect(combineChat({ ok: true, status: 200, data }, result)).toEqual({ ok: true, status: 200, data: { detail: data } });
  }
});

it.each([
  ["lost access", forbidden],
  ["a missing bot permission", notAdmin],
  ["a busy server, although the settings are refused", busy],
])("reports the detail failure on %s", (_name, failure) => {
  expect(combineChat(failure, forbidden)).toBe(failure);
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
  for (const [verifying, subtitle] of [[2, text.verifying(2)], [0, undefined]] as const) {
    hooks.slots = [];
    vi.stubGlobal("fetch", vi.fn(async (path: string) =>
      Response.json(path.endsWith("/settings") ? settings : path.endsWith("/members") ? { count: 0 } : { ...detail, verifying })));
    await vi.waitFor(() => expect(applications()).toBeDefined());
    expect(applications()!.props.subtitle).toBe(subtitle);
  }
});

it.each([
  ["an owner, with today's count", "owner", 3, settingsText().adsToday(3)],
  ["an owner, without a count when there is none today", "owner", 0, undefined],
  ["a manager", "manager", 3, settingsText().adsToday(3)],
] as const)("shows the ad records entry to %s", async (_name, role, adsToday, subtitle) => {
  const text = settingsText();
  resetStack([{ kind: "home" }, { kind: "chat", chatID: 1 }]);
  hooks.origin = stack.value[1]!.id;
  vi.stubGlobal("fetch", vi.fn(async (path: string) => Response.json(path.endsWith("/members") ? { count: 0 }
    : path.endsWith("/settings") ? settings : { ...detail, role, ads_today: adsToday })));
  const records = () => findAll(findAll(renderChat(1), Section).find(section => section.props.header === text.recordsAndLists), Cell);
  await vi.waitFor(() => expect(records().map(cell => cell.props.title)).toEqual([text.applications, text.adRecords, text.blacklist]));
  expect(records()[1]!.props.subtitle).toBe(subtitle);
  (records()[1]!.props.onClick as () => void)();
  expect(stack.value[2]!.page).toEqual({ kind: "ads", chatID: 1 });
});

it("names the settings it can copy, but not the access settings", async () => {
  resetStack([{ kind: "home" }, { kind: "chat", chatID: 1 }]);
  hooks.origin = stack.value[1]!.id;
  const spec = (feature: string, title: string) => ({ feature, title, groups: [], fields: [], values: {}, etag: "\"e1\"" });
  const specs = [spec("guard", "Verification"), spec("ads", "Ad blocking"), spec("commands", "Commands"), spec("access", "Access")];
  vi.stubGlobal("fetch", vi.fn(async (path: string) => Response.json(path.endsWith("/members") ? { count: 0 }
    : path.endsWith("/settings") ? { schema_version: 1, specs } : detail)));
  const copy = () => findAll(renderChat(1), Cell).find(cell => cell.props.title === settingsText().copySettings);
  await vi.waitFor(() => expect(copy()).toBeDefined());
  (copy()!.props.onClick as () => void)();
  expect(stack.value[2]!.page).toEqual({ kind: "copySettings", chatID: 1, titles: ["Verification", "Ad blocking", "Commands"] });
});

it("groups the entries by what they do", async () => {
  const text = settingsText();
  const spec = (feature: string) => ({ feature, title: feature, groups: [], fields: [], values: {}, etag: "\"e1\"" });
  vi.stubGlobal("fetch", vi.fn(async (path: string) => Response.json(path.endsWith("/members") ? { count: 0 }
    : path.endsWith("/settings") ? { schema_version: 1, specs: [spec("guard"), spec("commands"), spec("access")] } : detail)));
  const sections = () => findAll(renderChat(1), Section).slice(1)
    .map(section => [section.props.header, findAll(section, Cell).map(cell => cell.props.title)]);
  await vi.waitFor(() => expect(sections()).toEqual([
    [text.groupManagement, ["guard", "commands"]],
    [text.recordsAndLists, [text.applications, text.blacklist]],
    [text.groupSettings, ["access", text.copySettings]],
    [undefined, [text.purgeChat]],
  ]));
});

function respondAs(detailResponse: () => Response) {
  vi.stubGlobal("fetch", vi.fn(async (path: string) => {
    if (path.endsWith("/members")) {
      return Response.json({ count: 40 });
    }
    return path.endsWith("/settings") ? Response.json({ error: forbidden }, { status: 403 }) : detailResponse();
  }));
}

it("shows a manager only the card and the records", async () => {
  const text = settingsText();
  respondAs(() => Response.json({ ...detail, role: "manager" }));
  await vi.waitFor(() =>
    expect(findAll(renderChat(1), Cell).map(cell => cell.props.title)).toEqual([text.applications, text.blacklist]));
  expect(counts()).toEqual(["40", "1,204", "8"]);
  resetStack([{ kind: "home" }, { kind: "chat", chatID: 1 }]);
  hooks.origin = stack.value[1]!.id;
  hooks.slots = [];
  renderChat(1);
  await vi.waitFor(() => expect(findAll(renderChat(1), Cell)).toHaveLength(2));
  (findAll(renderChat(1), Cell)[0]!.props.onClick as () => void)();
  expect(stack.value[2]!.page).toEqual({ kind: "applications", chatID: 1, canEditSettings: false });
});

it("opens the claim page once a manager lost access", async () => {
  resetStack([{ kind: "home" }, { kind: "chat", chatID: 1 }]);
  hooks.origin = stack.value[1]!.id;
  respondAs(() => Response.json({ error: forbidden }, { status: 403 }));
  renderChat(1);
  await vi.waitFor(() => expect(stack.value.map(({ page }) => page.kind)).toEqual(["home", "claim"]));
});

const group = (id: number) => ({ id, title: `Group ${id}`, type: "supergroup", state: "active", guard_assigned: true });

it.each([
  ["both kinds of groups", [group(1)], [group(2)], [settingsText().myChats, settingsText().sharedChats]],
  ["only shared groups", [], [group(2)], [settingsText().sharedChats]],
  ["only own groups", [group(1)], [], [settingsText().myChats]],
  ["no groups", [], [], []],
])("lists %s on the home page", async (_name, chats, shared, headers) => {
  vi.stubGlobal("fetch", vi.fn(async () => Response.json({ chats, shared, maintainer: false, language: "" })));
  const render = () => {
    hooks.next = 0;
    return HomePage();
  };
  render();
  await settled();
  const page = render();
  expect(findAll(page, ChatSection).map(section => section.props.header)).toEqual(headers);
  expect(findAll(page, FullPage)).toHaveLength(headers.length === 0 ? 1 : 0);
});
