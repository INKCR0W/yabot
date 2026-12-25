import type { VNode } from "preact";
import { afterEach, describe, expect, it, vi } from "vitest";
import { tg } from "../../shared/tg";
import { Cell, FullPage, Section } from "../components";
import type { Page } from "../nav";
import { applyLanguage, uiLanguage } from "../language";
import { initialForm } from "../patch";
import { settingsSaved } from "../shown";
import { go, resetStack, stack } from "../store";
import { settingsText } from "../text";
import { ChatPage, combineChat } from "./chat";
import { LoadError } from "./common";
import { ChatSection, HomePage } from "./home";

// Renders a page by calling it, keeping memoized values and signals between calls in hook order; effects run once, as on mount.
const hooks = vi.hoisted(() => {
  const state = {
    slots: [] as unknown[],
    // Run when the page goes, and only after the next paint.
    cleanups: { layout: [] as (() => void)[], passive: [] as (() => void)[] },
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
vi.mock("preact/hooks", async original => {
  const useEffectOf = (kind: "layout" | "passive") => (effect: () => unknown) => void hooks.slot(() => {
    const cleanup = effect();
    if (typeof cleanup === "function") {
      hooks.cleanups[kind].push(cleanup as () => void);
    }
    return cleanup;
  });
  return {
    ...await original<typeof import("preact/hooks")>(),
    useMemo: (create: () => unknown) => hooks.slot(create),
    useRef: (current: unknown) => hooks.slot(() => ({ current })),
    useEffect: useEffectOf("passive"),
    useLayoutEffect: useEffectOf("layout"),
    useContext: () => hooks.origin,
  };
});
vi.mock("@preact/signals", async original => {
  const signals = await original<typeof import("@preact/signals")>();
  return { ...signals, useSignal: (value: unknown) => hooks.slot(() => signals.signal(value)) };
});

function renderChat(chatID: number) {
  hooks.next = 0;
  return ChatPage({ page: { kind: "chat", chatID } }) as VNode;
}

function unmountTop() {
  hooks.cleanups.layout.splice(0).forEach(cleanup => cleanup());
}

// Mounts the home or group page on top of the stack, as after opening it or coming back to it.
function mountTop() {
  unmountTop();
  hooks.cleanups.passive.splice(0).forEach(cleanup => cleanup());
  const { id, page } = stack.value[stack.value.length - 1]!;
  hooks.slots = [];
  hooks.origin = id;
  return () => {
    hooks.next = 0;
    if (page.kind === "home") {
      return HomePage({ page });
    }
    if (page.kind === "chat") {
      return ChatPage({ page });
    }
    throw new Error(`cannot mount ${page.kind}`);
  };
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
  hooks.cleanups = { layout: [], passive: [] };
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
    return HomePage({ page: { kind: "home" } });
  };
  render();
  await settled();
  const page = render();
  expect(findAll(page, ChatSection).map(section => section.props.header)).toEqual(headers);
  expect(findAll(page, FullPage)).toHaveLength(headers.length === 0 ? 1 : 0);
});

describe("coming back from a page above", () => {
  const spec = { feature: "guard", title: "Guard", groups: [], fields: [], values: { enabled: true }, etag: "\"e1\"" };
  const texts = (node: unknown, type: string) => findAll(node, type).map(({ props }) => props.children);

  function serve() {
    const answers = { title: "Group", count: 40, language: "", isForbidden: false };
    const waiting: (() => void)[] = [];
    let isHeld = false;
    vi.stubGlobal("fetch", vi.fn(async (path: string) => {
      if (isHeld) {
        await new Promise<void>(resolve => waiting.push(resolve));
      }
      if (answers.isForbidden) {
        return Response.json({ error: forbidden }, { status: 403 });
      }
      if (path.endsWith("/me/chats")) {
        return Response.json({ chats: [group(1)], shared: [], maintainer: false, language: answers.language });
      }
      return Response.json(path.endsWith("/members") ? { count: answers.count }
        : path.endsWith("/settings") ? { schema_version: 1, specs: [spec] } : { ...detail, title: answers.title });
    }));
    return {
      answers,
      hold: () => { isHeld = true; },
      release: (from = 0, count = waiting.length) => { waiting.splice(from, count).forEach(resolve => resolve()); },
      waiting,
    };
  }

  async function openChat() {
    resetStack([{ kind: "home" }, { kind: "chat", chatID: 1 }]);
    const render = mountTop();
    await vi.waitFor(() => expect(texts(render(), "dd")).toEqual(["40", "1,204", "8"]));
    return render;
  }

  const push = (page: Page) => go({ type: "push", page }, stack.value[stack.value.length - 1]!.id);
  const pop = () => go({ type: "pop" }, stack.value[stack.value.length - 1]!.id);

  it("shows the group at once and then what changed", async () => {
    const server = serve();
    await openChat();
    push({ kind: "ads", chatID: 1 });
    server.hold();
    server.answers.title = "Renamed";
    server.answers.count = 41;
    pop();

    const render = mountTop();
    expect(texts(render(), "h1")).toEqual(["Group"]);
    expect(texts(render(), "dd")).toEqual(["40", "1,204", "8"]);
    expect(server.waiting).toHaveLength(3);
    server.release();
    await vi.waitFor(() => expect(texts(render(), "h1")).toEqual(["Renamed"]));
    expect(texts(render(), "dd")).toEqual(["41", "1,204", "8"]);
  });

  it("shows the home page at once", async () => {
    const server = serve();
    resetStack([{ kind: "home" }]);
    const first = mountTop();
    await vi.waitFor(() => expect(findAll(first(), ChatSection)).toHaveLength(1));
    push({ kind: "chat", chatID: 1 });
    server.hold();
    pop();
    expect(findAll(mountTop()(), ChatSection)).toHaveLength(1);
    expect(server.waiting).toHaveLength(1);
  });

  async function startPurge() {
    const server = serve();
    resetStack([{ kind: "home" }]);
    const home = mountTop();
    await vi.waitFor(() => expect(findAll(home(), ChatSection)).toHaveLength(1));
    push({ kind: "chat", chatID: 1 });
    const chat = mountTop();
    const purge = () => findAll(chat(), Cell).find(cell => cell.props.title === settingsText().purgeChat);
    await vi.waitFor(() => expect(purge()).toBeDefined());
    vi.spyOn(tg, "showPopup").mockResolvedValue(true);
    server.hold();
    (purge()!.props.onClick as () => void)();
    await settled();
    expect(server.waiting).toHaveLength(1);
    return server;
  }

  it("shows the result once the group is deleted, over a home page that starts over", async () => {
    const server = await startPurge();
    server.release();
    await settled();
    expect(stack.value.map(({ page }) => page)).toEqual([{ kind: "home" }, { kind: "purged" }]);
  });

  it("shows nothing of a deleted group, even if the user has moved on", async () => {
    const server = await startPurge();
    push({ kind: "ads", chatID: 1 });
    server.release();
    await settled();
    pop();
    expect(findAll(mountTop()(), Cell)).toHaveLength(0);
    pop();
    expect(findAll(mountTop()(), ChatSection)).toHaveLength(0);
  });

  it("starts the home page over when the group is deleted while it is shown", async () => {
    const server = await startPurge();
    pop();
    const { id } = stack.value[0]!;
    const before = mountTop();
    expect(findAll(before(), ChatSection)).toHaveLength(1);
    server.release(0, 1);
    await settled();
    expect(stack.value[0]!.id).not.toBe(id);
    const after = mountTop();
    expect(findAll(after(), ChatSection)).toHaveLength(0);
    server.release(0, 1);
    await settled();
    before();
    expect(findAll(after(), ChatSection)).toHaveLength(0);
    expect(stack.value[0]!.page).toEqual({ kind: "home" });
  });

  it.each([
    ["home page", [{ kind: "home" }]],
    ["group", [{ kind: "home" }, { kind: "chat", chatID: 1 }]],
  ] as [string, Page[]][])("does not refresh the %s once it is left", async (_name, pages) => {
    serve();
    let activated = () => {};
    vi.spyOn(tg, "onActivated").mockImplementation(listener => {
      activated = listener;
      return () => {};
    });
    resetStack(pages);
    mountTop()();
    const requests = vi.mocked(fetch).mock.calls.length;
    unmountTop();
    activated();
    expect(vi.mocked(fetch).mock.calls).toHaveLength(requests);
  });

  it("ignores what an earlier visit to the group finds out", async () => {
    const server = serve();
    await openChat();
    server.hold();
    server.answers.title = "Renamed";
    for (const _ of [1, 2]) {
      push({ kind: "ads", chatID: 1 });
      pop();
      mountTop()();
    }
    expect(server.waiting).toHaveLength(6);
    server.release(3);
    await settled();
    server.answers.isForbidden = true;
    server.release();
    await settled();
    expect(stack.value.map(({ page }) => page.kind)).toEqual(["home", "chat"]);
  });

  it("keeps a language saved while the home page was still loading again", async () => {
    const server = serve();
    server.answers.language = "zh";
    resetStack([{ kind: "home" }]);
    const home = mountTop();
    await vi.waitFor(() => expect(findAll(home(), ChatSection)).toHaveLength(1));
    expect(uiLanguage.value).toBe("zh");
    push({ kind: "chat", chatID: 1 });
    server.hold();
    pop();
    mountTop()();
    push({ kind: "language", current: "" });
    unmountTop();
    applyLanguage("en");
    server.release();
    await settled();
    expect(uiLanguage.value).toBe("en");
    applyLanguage("");
  });

  it("loads a group that was left for the home page anew", async () => {
    const server = serve();
    await openChat();
    pop();
    push({ kind: "chat", chatID: 1 });
    server.hold();
    expect(findAll(mountTop()(), Cell)).toHaveLength(0);
  });

  it("opens a feature with what was saved in it before the group loads again", async () => {
    const server = serve();
    const open = (render: () => unknown) => {
      (findAll(render(), Cell).find(cell => cell.props.title === spec.title)!.props.onClick as () => void)();
      return stack.value[2]!.page as Extract<Page, { kind: "feature" }>;
    };
    expect(open(await openChat()).form.value.etag).toBe(spec.etag);
    settingsSaved(1, "guard", { etag: "\"e2\"", values: { enabled: false } });
    server.hold();
    pop();
    const again = open(mountTop());
    expect(again.spec).toMatchObject({ title: spec.title, etag: "\"e2\"", values: { enabled: false } });
    expect(again.form.value).toEqual(initialForm({ etag: "\"e2\"", values: { enabled: false } }));
  });

  it("loads the group anew after a save that failed", async () => {
    const server = serve();
    await openChat();
    push({ kind: "ads", chatID: 1 });
    settingsSaved(1, "guard", undefined);
    server.hold();
    pop();
    expect(findAll(mountTop()(), Cell)).toHaveLength(0);
  });
});
