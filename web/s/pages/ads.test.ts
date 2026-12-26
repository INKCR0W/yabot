import type { VNode } from "preact";
import { h } from "preact";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { language } from "../../shared/lang";
import { tg } from "../../shared/tg";
import { adActionText, adKindText, adPartText, adSourceText } from "../ads";
import type { AdRecord } from "../ads";
import { avatarURL } from "../applicant";
import { clockText, dayTimeText } from "../records";
import { closeOpenSheet, resetStack, stack } from "../store";
import { settingsText } from "../text";
import { AdsPage } from "./ads";

// Renders a whole page by calling its components. Each component keeps its hook state by its place in the page until a
// render leaves it out; an effect runs again when its dependencies change.
const hooks = vi.hoisted(() => {
  type Slot = { value?: unknown; deps?: unknown[]; cleanup?: unknown };
  const components = new Map<string, Slot[]>();
  const rendered = new Set<string>();
  let slots: Slot[] = [];
  let next = 0;
  // Also unmounts the components the last render left out.
  function finish() {
    for (const [key, unmounted] of components) {
      if (!rendered.has(key)) {
        components.delete(key);
        for (const { cleanup } of unmounted) {
          if (typeof cleanup === "function") {
            cleanup();
          }
        }
      }
    }
    rendered.clear();
  }
  return {
    enter(key: string) {
      slots = components.get(key) ?? [];
      components.set(key, slots);
      rendered.add(key);
      next = 0;
    },
    slot: () => slots[next++] ??= {},
    changed(slot: Slot, deps?: unknown[]) {
      const changed = !slot.deps || !deps || deps.some((value, index) => !Object.is(value, slot.deps![index]));
      slot.deps = deps;
      return changed;
    },
    finish,
  };
});
vi.mock("preact/hooks", async original => {
  const useMemo = (create: () => unknown, deps?: unknown[]) => {
    const slot = hooks.slot();
    if (hooks.changed(slot, deps)) {
      slot.value = create();
    }
    return slot.value;
  };
  return {
    ...await original<typeof import("preact/hooks")>(),
    useMemo,
    useCallback: (callback: unknown, deps?: unknown[]) => useMemo(() => callback, deps),
    useRef: (current: unknown) => useMemo(() => ({ current }), []),
    useState: (initial?: unknown) => {
      const slot = hooks.slot();
      if (!("value" in slot)) {
        slot.value = initial;
      }
      return [slot.value, (next: unknown) => {
        slot.value = typeof next === "function" ? next(slot.value) : next;
      }];
    },
    useEffect: (effect: () => unknown, deps?: unknown[]) => {
      const slot = hooks.slot();
      if (hooks.changed(slot, deps)) {
        if (typeof slot.cleanup === "function") {
          slot.cleanup();
        }
        slot.cleanup = effect();
      }
    },
    useContext: () => stack.value[stack.value.length - 1]!.id,
  };
});

vi.mock("@preact/signals", async original => {
  const signals = await original<typeof import("@preact/signals")>();
  return {
    ...signals,
    useSignal: (value: unknown) => {
      const slot = hooks.slot();
      return slot.value ??= signals.signal(value);
    },
  };
});

type Element = { type: string; props: Record<string, unknown>; children: Rendered[] };
type Rendered = Element | string;

function render(node: unknown, key = "page"): Rendered[] {
  if (Array.isArray(node)) {
    return node.flatMap((child, index) => render(child, `${key}/${(child as VNode | null)?.key ?? index}`));
  }
  if (typeof node === "string" || typeof node === "number") {
    return [String(node)];
  }
  if (node === null || typeof node !== "object") {
    return [];
  }
  const { type, props } = node as VNode<Record<string, unknown>>;
  if (typeof type === "function") {
    const own = `${key}/${type.name}`;
    hooks.enter(own);
    return render((type as (props: unknown) => unknown)(props), own);
  }
  return [{ type, props, children: render(props.children, key) }];
}

function elements(nodes: Rendered[]): Element[] {
  return nodes.flatMap(node => typeof node === "string" ? [] : [node, ...elements(node.children)]);
}

function textOf(node: Rendered): string {
  return typeof node === "string" ? node : node.children.map(textOf).join("");
}

type Pending = { request: string; answer: (status: number, body: unknown) => void };
let requests: Pending[] = [];
const text = settingsText();
const lang = language();
const settled = () => new Promise(resolve => setTimeout(resolve, 0));
const busy = { error: { code: "busy", message: "The server is busy." } };
const sentAt = 1796707260000;

const ad: AdRecord = {
  id: 12, user_id: 7000000001, name: "Mika Example", username: "invented", content: "text", text: "Easy money\nJust ask me", kind: "ad", source: "review",
  part: "text", message: "kept", member: "none", dismissed: false, sent_at: sentAt,
};
const nameless: AdRecord = {
  id: 11, user_id: 7000000002, content: "text", text: "Look at my page", kind: "unsure", source: "model", part: "text", message: "kept", member: "none",
  dismissed: false, sent_at: sentAt - 60_000,
};
const listOf = (entries: AdRecord[], next = "") => ({ entries, next, retention_days: 7 });

beforeEach(() => {
  requests = [];
  resetStack([{ kind: "home" }, { kind: "chat", chatID: 1 }, { kind: "ads", chatID: 1 }]);
  vi.stubGlobal("document", { addEventListener: () => {}, removeEventListener: () => {} });
  vi.stubGlobal("fetch", vi.fn((path: string, { method }: RequestInit) => new Promise(resolve => requests.push({
    request: `${method} ${path.replace("/api/v1/chats/1", "")}`,
    answer: (status, body) => resolve(Response.json(body, { status })),
  }))));
});
afterEach(() => {
  hooks.finish();
  hooks.finish();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  vi.useRealTimers();
});

async function answer(request: string, status: number, body: unknown) {
  const index = requests.findIndex(pending => pending.request === request);
  expect(index, request).toBeGreaterThanOrEqual(0);
  requests.splice(index, 1)[0]!.answer(status, body);
  await settled();
}

const press = (element: Element | undefined, event?: unknown) => (element!.props.onClick as (event: unknown) => void)(event);

function page() {
  const all = elements(render(h(AdsPage, { chatID: 1 })));
  hooks.finish();
  const byClass = (nodes: Element[], name: string) => nodes.filter(node => String(node.props.class).split(" ").includes(name));
  const button = (nodes: Element[], label: string) => nodes.find(node => node.type === "button" && textOf(node) === label);
  const sheet = all.find(node => node.props.role === "dialog");
  const inSheet = elements(sheet ? [sheet] : []);
  return {
    rows: byClass(all, "settings-cell").filter(cell => byClass(elements([cell]), "settings-badge").length > 0).map(cell => ({
      cell,
      parts: ["settings-cell-title", "settings-cell-subtitle", "settings-badge"].map(name => textOf(byClass(elements([cell]), name)[0]!)),
    })),
    subtitle: byClass(all, "settings-cell-subtitle")[0],
    footer: byClass(all, "settings-section-footer").map(textOf),
    empty: [...byClass(all, "settings-full-page-title"), ...byClass(all, "settings-full-page-message")].map(textOf),
    filter: (label: string) => button(all, label),
    input: all.find(node => node.type === "input")!,
    more: button(all, text.loadMore),
    sheet: sheet && {
      name: byClass(inSheet, "person-name").map(textOf),
      usernames: byClass(inSheet, "person-username").map(textOf),
      sections: inSheet.filter(node => node.type === "section").map(section => [
        textOf(elements([section]).find(node => node.type === "h3")!),
        ...byClass(elements([section]), "person-row").map(row => elements([row]).slice(1).filter(node => node.type !== "button").map(textOf)),
      ]),
      avatar: inSheet.find(node => node.type === "img")?.props.src,
      loading: inSheet.some(node => node.props["aria-label"] === text.loading),
      retry: button(inSheet, text.retry),
      id: inSheet.find(node => String(node.props["aria-label"]).startsWith(`${text.copyUserID}: `))?.props["aria-label"],
      actions: byClass(inSheet, "person-action"),
      footer: byClass(inSheet, "settings-section-footer").map(({ props, children }) => [props.role, children.map(textOf).join("")]),
      close: inSheet.find(node => node.props["aria-label"] === text.close),
    },
  };
}

async function openList(entries: AdRecord[], next?: string) {
  page();
  await answer("GET /ads", 200, listOf(entries, next));
}

async function openRecord(record: AdRecord) {
  await openList([record]);
  const row = { focus: vi.fn() };
  press(page().rows[0]!.cell, { currentTarget: row });
  return row;
}

const messageSection = (record: AdRecord) => [text.message, [record.text]];
const verdictSection = (record: AdRecord) => [
  text.adVerdict,
  [text.adKind, adKindText(record.kind, lang)],
  [text.adPart, adPartText(record.part, lang)],
  [text.adSource, adSourceText(record.source, lang)],
  [text.sentAt, dayTimeText(record.sent_at, new Date(), lang)],
  [text.adAction, adActionText(record, lang)],
];

it("lists who wrote what and when, with the ID of a sender without a name", async () => {
  await openList([ad, nameless]);
  const { rows, subtitle, footer } = page();
  expect(rows.map(({ parts }) => parts)).toEqual([
    ["Mika Example", `${clockText(ad.sent_at)} · ${ad.text}`, "Recorded only"],
    ["7000000002", `${clockText(nameless.sent_at)} · ${nameless.text}`, "Unsure"],
  ]);
  expect(subtitle!.props.class).toContain("settings-ellipsis");
  expect(footer).toEqual([text.adRecordsFooter(7)]);
});

it("adds the next page to the list", async () => {
  await openList([ad], "1796707260.12");
  expect(page().footer).toEqual([text.adRecordsFooter(7)]);
  press(page().more);
  await answer("GET /ads?before=1796707260.12", 200, listOf([nameless]));
  expect(page().rows).toHaveLength(2);
  expect(page().more).toBeUndefined();
});

it("refreshes the chosen filter when the app returns and keeps the list if that fails", async () => {
  const listeners = new Set<() => void>();
  vi.spyOn(tg, "onActivated").mockImplementation(listener => {
    listeners.add(listener);
    return () => listeners.delete(listener);
  });
  await openList([ad, nameless]);
  press(page().filter(text.adFilters.unsure));
  page();
  await answer("GET /ads?kind=unsure", 200, listOf([nameless]));
  listeners.forEach(activated => activated());
  await answer("GET /ads?kind=unsure", 503, busy);
  expect(page().rows).toHaveLength(1);
  listeners.forEach(activated => activated());
  await answer("GET /ads?kind=unsure", 200, listOf([]));
  expect(page().rows).toHaveLength(0);
  expect(requests).toEqual([]);
});

it("tells an empty filter from having no records at all", async () => {
  await openList([]);
  expect(page().empty).toEqual([text.noAdRecords, text.noAdRecordsHint(7)]);
  press(page().filter(text.adFilters.adult));
  expect(page().filter(text.adFilters.adult)!.props["aria-pressed"]).toBe(true);
  await answer("GET /ads?kind=adult", 200, listOf([]));
  expect(page().empty).toEqual([text.noMatchingApplications]);
});

it("searches within the chosen filter once typing pauses", async () => {
  await openList([ad, nameless]);
  press(page().filter(text.adFilters.unsure));
  page();
  await answer("GET /ads?kind=unsure", 200, listOf([nameless]));
  vi.useFakeTimers();
  try {
    (page().input.props.onInput as (event: unknown) => void)({ currentTarget: { value: " mika " } });
    page();
    await vi.advanceTimersByTimeAsync(399);
    page();
    expect(requests).toHaveLength(0);
    await vi.advanceTimersByTimeAsync(1);
    page();
  } finally {
    vi.useRealTimers();
  }
  await answer("GET /ads?kind=unsure&search=mika", 200, listOf([]));
  expect(page().empty).toEqual([text.noMatchingApplications, text.searchHint]);
});

it("opens the claim page once access is lost", async () => {
  page();
  await answer("GET /ads", 403, { error: { code: "forbidden", message: "Access denied." } });
  expect(stack.value.map(({ page }) => page.kind)).toEqual(["home", "claim"]);
});

it("shows the record at once and the profile when it arrives", async () => {
  await openRecord(ad);
  const opened = page().sheet!;
  expect(opened).toMatchObject({ id: `${text.copyUserID}: 7000000001`, name: ["Mika Example"], usernames: ["@invented"], loading: true });
  expect(opened.sections.slice(0, 2)).toEqual([messageSection(ad), verdictSection(ad)]);
  await answer("GET /ads/12", 200, { record: ad, handler: null, others: [], profile: { first_name: "Mika", status: "member" }, blacklisted: false });
  expect(page().sheet).toMatchObject({
    name: ["Mika"], usernames: [], loading: false,
    sections: [messageSection(ad), verdictSection(ad), [text.telegramProfile, [text.inThisGroup, "Member"]]],
  });
});

it("shows what was done since the list loaded", async () => {
  await openRecord(ad);
  page();
  const handled: AdRecord = { ...ad, message: "deleted", member: "banned" };
  await answer("GET /ads/12", 200, { record: handled, handler: null, others: [], profile: null, blacklisted: true });
  expect(page().sheet!.sections).toContainEqual(verdictSection(handled));
});

it.each([
  [{ id: 7000000009, name: "Kit Lane" }, "Kit Lane"],
  [{ id: 7000000009 }, "7000000009"],
])("says who chose the last action: %j", async (handler, name) => {
  await openRecord(ad);
  page();
  await answer("GET /ads/12", 200, { record: ad, handler, others: [], profile: null, blacklisted: false });
  expect(page().sheet!.sections[1]).toEqual([...verdictSection(ad), [text.handledBy, name]]);
});

it("hides the last handler after an action until the refresh names the new one", async () => {
  await openRecord(ad);
  page();
  const detail = { record: ad, others: [], profile: null, blacklisted: false };
  await answer("GET /ads/12", 200, { ...detail, handler: { id: 7000000009, name: "Kit Lane" } });
  press(page().sheet!.actions.at(-1));
  await settled();
  const record = { ...ad, dismissed: true };
  await answer("POST /ads/12/dismiss", 200, { record });
  expect(page().sheet!.sections[1]).toEqual(verdictSection(record));
  await vi.waitFor(() => {
    page();
    expect(requests).toHaveLength(1);
  }, 3000);
  await answer("GET /ads/12", 200, { ...detail, record, handler: { id: 7000000008, name: "Ada Lane" } });
  expect(page().sheet!.sections[1]).toEqual([...verdictSection(record), [text.handledBy, "Ada Lane"]]);
});

it("says that the name of the sender was the ad", async () => {
  await openRecord(ad);
  page();
  await answer("GET /ads/12", 200, { record: { ...ad, part: "name" }, handler: null, others: [], profile: null, blacklisted: false });
  expect(page().sheet!.sections[1]).toContainEqual(["Found in", "Name"]);
});

it("names the sticker pack or the contact that a record is about", async () => {
  const sticker: AdRecord = { ...ad, content: "sticker" };
  await openRecord(sticker);
  page();
  const others: AdRecord[] = [{ ...nameless, content: "contact" }];
  await answer("GET /ads/12", 200, { record: sticker, handler: null, others, profile: { status: "member" }, blacklisted: false });
  const { sections } = page().sheet!;
  expect(sections[0]).toEqual(["Sticker pack name", [sticker.text]]);
  expect(sections[1]).toContainEqual(["Found in", "Sticker pack name"]);
  expect(sections[3]![1]).toContain("[Contact] Look at my page");
});

it("lists the other records of the sender last", async () => {
  await openRecord(ad);
  page();
  const long: AdRecord = { ...ad, id: 9, text: "y".repeat(200), message: "deleted", sent_at: sentAt - 86_400_000 };
  await answer("GET /ads/12", 200, { record: ad, handler: null, others: [nameless, long], profile: { status: "member" }, blacklisted: false });
  const { sections } = page().sheet!;
  expect(sections[2]![0]).toBe(text.telegramProfile);
  const row = (record: AdRecord, preview: string, badge: string) => {
    const time = dayTimeText(record.sent_at, new Date(), lang);
    return [time + preview, time, preview, badge];
  };
  expect(sections[3]).toEqual([
    text.otherAdRecords,
    row(nameless, "Look at my page", "Unsure"),
    row(long, "y".repeat(100), "Deleted"),
  ]);
});

it("names a sender without a saved name from the profile", async () => {
  await openRecord(nameless);
  expect(page().sheet!.name).toEqual([""]);
  await answer("GET /ads/11", 200, { record: nameless, handler: null, others: [], profile: { first_name: "Dana", last_name: "Reyes" }, blacklisted: false });
  expect(page().sheet!.name).toEqual(["Dana Reyes"]);
});

it.each([
  ["the server is busy", 503, busy, busy.error.message],
  ["Telegram has no profile", 200, { record: ad, handler: null, others: [], profile: null, blacklisted: false }, text.profileFailed],
])("keeps the record and loads the profile again on retry when %s", async (_name, status, body, message) => {
  await openRecord(ad);
  page();
  await answer("GET /ads/12", status, body);
  expect(page().sheet).toMatchObject({
    name: ["Mika Example"], usernames: ["@invented"], sections: [messageSection(ad), verdictSection(ad), [text.telegramProfile, [message]]],
  });
  press(page().sheet!.retry);
  expect(page().sheet!.loading).toBe(true);
  await answer("GET /ads/12", 200, { record: ad, handler: null, others: [], profile: { status: "left" }, blacklisted: false });
  expect(page().sheet!.sections[2]).toEqual([text.telegramProfile, [text.inThisGroup, "Not in the group"]]);
});

it("loads a photo only by the current username, which may differ from the one in the record", async () => {
  await openRecord(ad);
  expect(page().sheet).toMatchObject({ usernames: ["@invented"], avatar: undefined });
  await answer("GET /ads/12", 200, { record: ad, handler: null, others: [], profile: { first_name: "Mika", usernames: ["renamed"] }, blacklisted: false });
  expect(page().sheet).toMatchObject({ usernames: ["@renamed"], avatar: avatarURL("renamed") });
});

it.each([
  ["an ad that was only recorded", {}, [text.deleteAndBan, text.deleteOnly, text.notAnAd], text.notAnAdHint],
  ["a message that is too old to delete", { sent_at: sentAt - 48 * 3_600_000 }, [text.ban, text.notAnAd], text.notAnAdHint],
  ["a deleted message", { message: "deleted" }, [text.ban, text.notAnAd], text.deletedForGood],
  ["a sender who was banned", { message: "deleted", member: "banned" }, [text.notAnAdUnban], text.deletedForGood, true],
  ["a ban without the deletion", { message: "failed", member: "banned" }, [text.deleteMessage, text.notAnAdUnban], undefined, true],
  ["a ban that failed", { message: "deleted", member: "failed" }, [text.ban, text.notAnAdUnban], text.deletedForGood, true],
  ["a sender who was banned elsewhere", {}, [text.deleteMessage, text.notAnAdUnban], undefined, true],
  ["a sender who was unbanned elsewhere", { message: "deleted", member: "banned" }, [text.ban, text.notAnAd], text.deletedForGood],
  ["a mistake", { dismissed: true }, [text.deleteAndBan, text.deleteOnly], undefined],
] as const)("offers what can still be done about %s", async (_name, change, labels, hint, blacklisted: boolean = false) => {
  vi.setSystemTime(sentAt);
  const record: AdRecord = { ...ad, ...change };
  await openRecord(record);
  expect(page().sheet!.actions).toEqual([]);
  await answer("GET /ads/12", 200, { record, handler: null, others: [], profile: null, blacklisted });
  expect(page().sheet!.actions.map(textOf)).toEqual(labels);
  expect(page().sheet!.footer).toEqual(hint ? [[undefined, hint]] : []);
});

it.each([
  [0, "ban", { message: "deleted", member: "banned" }, "removed", ["status", text.banOutcomes.removed], [text.notAnAdUnban]],
  [0, "ban", { message: "failed", member: "banned" }, "removed", ["alert", text.messageNotDeleted], [text.deleteMessage, text.notAnAdUnban]],
  [0, "ban", { message: "deleted", member: "failed" }, "no_permission", ["alert", text.banOutcomes.no_permission], [text.ban, text.notAnAdUnban]],
  [1, "delete", { message: "deleted" }, undefined, ["status", text.messageDeleted], [text.ban, text.notAnAd]],
  [1, "delete", { message: "failed" }, undefined, ["alert", text.messageNotDeleted], [text.deleteAndBan, text.deleteOnly, text.notAnAd]],
  [2, "dismiss", { dismissed: true }, undefined, ["status", text.adDismissed], [text.deleteAndBan, text.deleteOnly]],
] as const)("carries out button %i, %s, and reloads the list on close", async (button, action, change, outcome, notice, buttons) => {
  vi.setSystemTime(sentAt);
  const popup = vi.spyOn(tg, "showPopup").mockResolvedValue(true);
  await openRecord(ad);
  page();
  await answer("GET /ads/12", 200, { record: ad, handler: { id: 7000000009, name: "Kit Lane" }, others: [], profile: null, blacklisted: false });
  press(page().sheet!.actions[button]);
  await settled();
  expect(popup.mock.calls).toEqual(action === "dismiss" ? [] : [[{
    ...(action === "ban"
      ? { title: text.banTitle("Mika Example"), message: text.adBanMessage, confirmText: text.ban }
      : { title: text.deleteMessageTitle, message: text.deleteMessageMessage, confirmText: text.delete }),
    cancelText: text.cancel,
    destructive: true,
  }]]);
  expect(page().sheet!.actions.every(({ props }) => props.disabled)).toBe(true);
  const record: AdRecord = { ...ad, ...change };
  await answer(`POST /ads/12/${action}`, 200, { record, outcome });
  const { sheet } = page();
  expect(sheet!.footer).toEqual([notice]);
  expect(sheet!.actions.map(textOf)).toEqual(buttons);
  expect(sheet!.sections[1]).toEqual(verdictSection(record));
  expect(requests).toEqual([]);
  press(sheet!.close);
  page();
  expect(requests.map(({ request }) => request)).toEqual(["GET /ads"]);
});

it("changes nothing when an admin declines, or when the sender became one", async () => {
  vi.setSystemTime(sentAt);
  const popup = vi.spyOn(tg, "showPopup").mockResolvedValue(false);
  await openRecord(ad);
  page();
  await answer("GET /ads/12", 200, { record: ad, handler: null, others: [], profile: null, blacklisted: false });
  press(page().sheet!.actions[0]);
  await settled();
  expect(requests).toEqual([]);
  popup.mockResolvedValue(true);
  press(page().sheet!.actions[0]);
  await settled();
  await answer("POST /ads/12/ban", 200, { record: ad, outcome: "target_admin" });
  expect(page().sheet!.footer).toEqual([["alert", text.banOutcomes.target_admin]]);
  press(page().sheet!.close);
  page();
  expect(requests).toEqual([]);
});

it("does not report a message that was too old to delete", async () => {
  const old: AdRecord = { ...ad, message: "failed", sent_at: sentAt - 48 * 3_600_000 };
  vi.setSystemTime(sentAt);
  vi.spyOn(tg, "showPopup").mockResolvedValue(true);
  await openRecord(old);
  page();
  await answer("GET /ads/12", 200, { record: old, handler: null, others: [], profile: null, blacklisted: false });
  press(page().sheet!.actions[0]);
  await settled();
  await answer("POST /ads/12/ban", 200, { record: { ...old, member: "banned" }, outcome: "removed" });
  expect(page().sheet!.footer).toEqual([["status", text.banOutcomes.removed]]);
});

it("still offers to unban after a deletion", async () => {
  vi.setSystemTime(sentAt);
  vi.spyOn(tg, "showPopup").mockResolvedValue(true);
  await openRecord(ad);
  page();
  await answer("GET /ads/12", 200, { record: ad, handler: null, others: [], profile: null, blacklisted: true });
  press(page().sheet!.actions[0]);
  await settled();
  await answer("POST /ads/12/delete", 200, { record: { ...ad, message: "deleted" } });
  expect(page().sheet!.actions.map(textOf)).toEqual([text.notAnAdUnban]);
});

it("offers to unban until the ad is dismissed", async () => {
  vi.setSystemTime(sentAt);
  await openRecord(ad);
  page();
  await answer("GET /ads/12", 200, { record: ad, handler: null, others: [], profile: null, blacklisted: true });
  press(page().sheet!.actions[1]);
  await settled();
  await answer("POST /ads/12/dismiss", 200, { record: { ...ad, dismissed: true } });
  expect(page().sheet!.footer).toEqual([["status", text.adDismissedUnbanned]]);
  expect(page().sheet!.actions.map(textOf)).toEqual([text.deleteAndBan, text.deleteOnly]);
});

it("does nothing once the record is closed behind the popup", async () => {
  vi.setSystemTime(sentAt);
  let confirm = (_confirmed: boolean) => {};
  vi.spyOn(tg, "showPopup").mockReturnValue(new Promise(resolve => { confirm = resolve; }));
  await openRecord(ad);
  page();
  await answer("GET /ads/12", 200, { record: ad, handler: null, others: [], profile: null, blacklisted: false });
  press(page().sheet!.actions[0]);
  press(page().sheet!.close);
  page();
  confirm(true);
  await settled();
  expect(requests).toEqual([]);
});

it("opens the claim page when access was lost before an action", async () => {
  vi.setSystemTime(sentAt);
  await openRecord(ad);
  page();
  await answer("GET /ads/12", 200, { record: ad, handler: null, others: [], profile: null, blacklisted: false });
  press(page().sheet!.actions[2]);
  await settled();
  await answer("POST /ads/12/dismiss", 403, { error: { code: "forbidden", message: "Access denied." } });
  expect(stack.value.at(-1)!.page.kind).toBe("claim");
});

it("offers no retry for a record that is gone", async () => {
  await openRecord(ad);
  page();
  await answer("GET /ads/12", 404, { error: { code: "not_found", message: "Not found." } });
  const { sheet } = page();
  expect(sheet!.sections).toEqual([messageSection(ad), verdictSection(ad), [text.telegramProfile, ["Not found."]]]);
  expect(sheet!.retry).toBeUndefined();
});

it.each([
  ["the close button", () => press(page().sheet!.close)],
  ["Back", () => expect(closeOpenSheet()).toBe(true)],
])("closes the record with %s and returns to its row", async (_name, close) => {
  const row = await openRecord(ad);
  page();
  close();
  expect(page().sheet).toBeUndefined();
  expect(row.focus).toHaveBeenCalledExactlyOnceWith({ preventScroll: true });
  expect(closeOpenSheet()).toBe(false);
});
