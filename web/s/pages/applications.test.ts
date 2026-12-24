import type { VNode } from "preact";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { tg } from "../../shared/tg";
import type { ApplicantDetail } from "../applicant";
import type { Application, ApplicationFilter } from "../applications";
import { FullPage } from "../components";
import { NameTitle } from "../components/loading";
import { resetStack, stack } from "../store";
import { settingsText } from "../text";
import { ApplicantSheet } from "./applicant";
import { ApplicationsPage } from "./applications";
import { RecordsPage } from "./records";
import { SheetActions } from "./sheet-actions";

// Renders a component by calling it, keeping hook state between calls; an effect runs again when its dependencies change.
const hooks = vi.hoisted(() => {
  type Slot = { value?: unknown; deps?: unknown[]; cleanup?: unknown };
  const state = {
    slots: [] as Slot[],
    next: 0,
    slot(): Slot {
      return state.slots[state.next++] ??= {};
    },
    changed(slot: Slot, deps?: unknown[]) {
      const changed = !slot.deps || !deps || deps.some((value, index) => !Object.is(value, slot.deps![index]));
      slot.deps = deps;
      return changed;
    },
    unmount() {
      for (const { cleanup } of state.slots) {
        if (typeof cleanup === "function") {
          cleanup();
        }
      }
      state.slots = [];
    },
  };
  return state;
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

function findAll(node: unknown, matches: (vnode: VNode<Record<string, unknown>>) => boolean): VNode<Record<string, unknown>>[] {
  if (Array.isArray(node)) {
    return node.flatMap(child => findAll(child, matches));
  }
  if (node === null || typeof node !== "object" || !("type" in node)) {
    return [];
  }
  const vnode = node as VNode<Record<string, unknown>>;
  return [...(matches(vnode) ? [vnode] : []), ...findAll([vnode.props.children, vnode.props.title], matches)];
}

type Pending = { method: string; path: string; answer: (status: number, body: unknown) => void };
let requests: Pending[] = [];
const text = settingsText();
const settled = () => new Promise(resolve => setTimeout(resolve, 0));
const base = "/api/v1/chats/1";

beforeEach(() => {
  requests = [];
  resetStack([{ kind: "home" }, { kind: "applications", chatID: 1, canEditSettings: true }]);
  vi.stubGlobal("document", { addEventListener: () => {}, removeEventListener: () => {} });
  vi.stubGlobal("fetch", vi.fn((path: string, { method }: RequestInit) => new Promise(resolve => requests.push({
    method: method!, path, answer: (status, body) => resolve(Response.json(body, { status })),
  }))));
});
afterEach(() => {
  hooks.unmount();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const entry = (id: number, status = "approved"): Application => ({ id, status, reason: "", requested_at: 1796709900000 + id });

function pageTree(canEditSettings = true, initialFilter?: ApplicationFilter) {
  hooks.next = 0;
  const { props } = ApplicationsPage({ chatID: 1, canEditSettings, initialFilter });
  return RecordsPage(props as Parameters<typeof RecordsPage>[0]);
}

function renderPage(canEditSettings = true, initialFilter?: ApplicationFilter) {
  const page = pageTree(canEditSettings, initialFilter);
  const list = findAll(page, vnode => "pager" in vnode.props)[0]!;
  const rows = (list.type as (props: unknown) => unknown)(list.props);
  return {
    search: findAll(page, vnode => vnode.type === "input")[0]!,
    clear: findAll(page, vnode => vnode.props.class === "app-search-clear")[0],
    titles: findAll(rows, vnode => "ellipsis" in vnode.props).map(vnode => vnode.props.title),
    emptyHint: findAll(rows, vnode => vnode.type === FullPage)[0]?.props.message,
    chip: (label: string) => findAll(page, vnode => vnode.type === "button" && vnode.props.children === label)[0]!,
    footer: findAll(rows, vnode => "footer" in vnode.props).at(-1)?.props.footer,
    ids: findAll(rows, vnode => vnode.type === NameTitle).map(vnode => vnode.props.id),
    emptyTitle: findAll(rows, vnode => vnode.type === FullPage)[0]?.props.title,
  };
}

function choose(label: string) {
  (renderPage().chip(label).props.onClick as () => void)();
  return renderPage();
}

it("shows only the chosen filter's records when an earlier filter answers late", async () => {
  renderPage();
  const { chip } = choose(text.applicationFilters.approved);
  expect(chip(text.applicationFilters.approved).props["aria-pressed"]).toBe(true);
  choose(text.applicationFilters.declined);
  expect(requests.map(({ path }) => path)).toEqual([
    `${base}/applications`, `${base}/applications?status=approved`, `${base}/applications?status=declined`,
  ]);
  requests[2]!.answer(200, { entries: [entry(3, "declined")], next: "", retention_days: 30 });
  await settled();
  requests[1]!.answer(200, { entries: [entry(2)], next: "", retention_days: 30 });
  requests[0]!.answer(200, { entries: [entry(1)], next: "", retention_days: 30 });
  await settled();
  expect(renderPage().ids).toEqual([3]);
});

it("opens on the missed requests from a notice link", () => {
  const { chip } = renderPage(false, "missed");
  expect(chip(text.applicationFilters.missed).props["aria-pressed"]).toBe(true);
  expect(requests.map(({ path }) => path)).toEqual([`${base}/applications?status=missed`]);
});

it("mentions the retention setting only to those who can change it", async () => {
  renderPage();
  requests[0]!.answer(200, { entries: [entry(1)], next: "", retention_days: 30 });
  await settled();
  expect(renderPage(true).footer).toBe(text.applicationsFooter(30, true));
  expect(renderPage(false).footer).toBe(text.applicationsFooter(30, false));
  expect(text.applicationsFooter(30, true)).not.toBe(text.applicationsFooter(30, false));
});

it("ignores a late refusal of an earlier filter", async () => {
  renderPage();
  choose(text.applicationFilters.declined);
  requests[1]!.answer(200, { entries: [entry(3, "declined")], next: "", retention_days: 30 });
  requests[0]!.answer(403, { error: { code: "forbidden", message: "Access denied." } });
  await settled();
  expect(renderPage().ids).toEqual([3]);
  expect(stack.value).toHaveLength(2);
  expect(stack.value[1]).toMatchObject({ page: { kind: "applications" } });
});

function type(value: string) {
  (renderPage().search.props.onInput as (event: unknown) => void)({ currentTarget: { value } });
  renderPage();
}

it("searches within the chosen filter once typing pauses", async () => {
  vi.useFakeTimers();
  try {
    renderPage();
    choose(text.applicationFilters.declined);
    requests = [];
    type("mi");
    await vi.advanceTimersByTimeAsync(300);
    type(" mika ");
    await vi.advanceTimersByTimeAsync(399);
    renderPage();
    expect(requests).toHaveLength(0);
    await vi.advanceTimersByTimeAsync(1);
    renderPage();
    expect(requests.map(({ path }) => path)).toEqual([`${base}/applications?status=declined&search=mika`]);
    requests[0]!.answer(200, { entries: [], next: "", retention_days: 30 });
    await vi.advanceTimersByTimeAsync(0);
    expect(renderPage()).toMatchObject({ emptyTitle: text.noMatchingApplications, emptyHint: text.searchHint });
    (renderPage().clear!.props.onClick as () => void)();
    expect(renderPage().clear).toBeUndefined();
    expect(requests.map(({ path }) => path).at(-1)).toBe(`${base}/applications?status=declined`);
  } finally {
    vi.useRealTimers();
  }
});

it("shows the name saved with the request and looks up only the missing ones", async () => {
  renderPage();
  requests[0]!.answer(200, { entries: [
    { ...entry(1), name: "Dana", username: "invented" }, { ...entry(2), name: "Lee" }, entry(3),
  ], next: "", retention_days: 30 });
  await settled();
  const { titles, ids } = renderPage();
  expect(titles.slice(0, 2)).toEqual(["Dana · @invented", "Lee"]);
  expect(ids).toEqual([3]);
});

it("passes the saved name to the applicant's details", async () => {
  renderPage();
  requests[0]!.answer(200, { entries: [{ ...entry(1), name: "Dana" }], next: "", retention_days: 30 });
  await settled();
  const list = findAll(pageTree(), vnode => "pager" in vnode.props)[0]!;
  (list.props.onOpen as (opened: Application, row: unknown) => void)({ ...entry(1), name: "Dana" }, { focus: () => {} });
  expect(findAll(pageTree(), vnode => vnode.type === ApplicantSheet)[0]!.props.listName).toBe("Dana");
});

it("tells an empty filter from having no records at all", async () => {
  const none = { entries: [], next: "", retention_days: 30 };
  renderPage();
  requests[0]!.answer(200, none);
  await settled();
  expect(renderPage().emptyTitle).toBe(text.noApplications);
  choose(text.applicationFilters.other);
  requests[1]!.answer(200, none);
  await settled();
  expect(renderPage().emptyTitle).toBe(text.noMatchingApplications);
});

const detail: ApplicantDetail = { id: 7, applications: [entry(7)], retention_days: 30, profile: null, blacklisted: false };
const onChanged = vi.fn();

function renderSheet() {
  hooks.next = 0;
  const page = ApplicantSheet({ chatID: 1, canEditSettings: true, entry: entry(7), listName: "Dana", onClose: () => {}, onChanged });
  const actions = findAll(page, vnode => vnode.type === SheetActions)[0];
  const sheet = actions && SheetActions(actions.props as unknown as Parameters<typeof SheetActions>[0]);
  const action = findAll(sheet, vnode => vnode.props.class === "person-action")[0];
  const notice = findAll(sheet, vnode => vnode.props.class === "settings-section-footer" && "role" in vnode.props)[0];
  return {
    label: action?.props.children,
    click: () => (action!.props.onClick as () => void)(),
    notice: notice && [notice.props.role, notice.props.children],
  };
}

async function openSheet() {
  onChanged.mockReset();
  renderSheet();
  requests[0]!.answer(200, detail);
  await settled();
}

it("bans once, keeps the result on screen while refreshing and reports the change on close", async () => {
  const popup = vi.spyOn(tg, "showPopup").mockResolvedValue(true);
  await openSheet();
  const shown = renderSheet();
  expect(shown.label).toBe(text.ban);
  shown.click();
  shown.click();
  await settled();
  expect(popup).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ title: text.banTitle("Dana"), destructive: true }));
  expect(requests.slice(1).map(({ method, path }) => `${method} ${path}`)).toEqual([`POST ${base}/applicants/7/ban`]);
  requests[1]!.answer(200, { outcome: "no_permission" });
  await settled();
  expect(renderSheet()).toMatchObject({ label: text.unban, notice: ["alert", text.banOutcomes.no_permission] });
  await vi.waitFor(() => {
    renderSheet();
    expect(requests).toHaveLength(3);
  }, 3000);
  requests[2]!.answer(503, { error: { code: "busy", message: "Busy." } });
  await settled();
  expect(renderSheet()).toMatchObject({ label: text.unban, notice: ["alert", text.banOutcomes.no_permission] });
  expect(onChanged).not.toHaveBeenCalled();
  hooks.unmount();
  expect(onChanged).toHaveBeenCalledOnce();
});

it("does not let a refresh that was running bring back the state before the next change", async () => {
  vi.spyOn(tg, "showPopup").mockResolvedValue(true);
  await openSheet();
  renderSheet().click();
  await settled();
  requests[1]!.answer(200, { outcome: "absent" });
  await settled();
  await vi.waitFor(() => {
    renderSheet();
    expect(requests).toHaveLength(3);
  }, 3000);
  renderSheet().click();
  requests[3]!.answer(200, { ok: true });
  await settled();
  requests[2]!.answer(200, { ...detail, blacklisted: true });
  await settled();
  expect(renderSheet()).toMatchObject({ label: text.ban, notice: ["status", text.unbanned] });
});

it.each([
  ["the target is an admin", 200, { outcome: "target_admin" }, text.banOutcomes.target_admin],
  ["the list is full", 409, { error: { code: "limit_reached", message: "Full." } }, text.blacklistFull],
])("changes nothing when %s", async (_name, status, body, message) => {
  vi.spyOn(tg, "showPopup").mockResolvedValue(true);
  await openSheet();
  renderSheet().click();
  await settled();
  requests[1]!.answer(status, body);
  await settled();
  expect(renderSheet()).toMatchObject({ label: text.ban, notice: ["alert", message] });
  expect(requests).toHaveLength(2);
  hooks.unmount();
  expect(onChanged).not.toHaveBeenCalled();
});

it("ignores a lost permission reported after the sheet closed", async () => {
  vi.spyOn(tg, "showPopup").mockResolvedValue(true);
  await openSheet();
  renderSheet().click();
  await settled();
  hooks.unmount();
  requests[1]!.answer(403, { error: { code: "forbidden", message: "Denied." } });
  await settled();
  expect(stack.value.map(({ page }) => page.kind)).toEqual(["home", "applications"]);
  expect(onChanged).not.toHaveBeenCalled();
});

it("reports a ban that finishes after the sheet closed", async () => {
  vi.spyOn(tg, "showPopup").mockResolvedValue(true);
  await openSheet();
  renderSheet().click();
  await settled();
  hooks.unmount();
  requests[1]!.answer(200, { outcome: "removed" });
  await settled();
  expect(onChanged).toHaveBeenCalledOnce();
});
