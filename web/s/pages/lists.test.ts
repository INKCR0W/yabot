import type { VNode } from "preact";
import { h } from "preact";
import { signal } from "@preact/signals";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { tg } from "../../shared/tg";
import { applyLanguage } from "../language";
import { initialForm } from "../patch";
import type { ShownChat } from "../shown";
import { go, resetStack, stack, unsaved } from "../store";
import { settingsText } from "../text";
import { FeaturePage } from "./feature";
import { LanguagePage } from "./language";
import { MyDataPage } from "./my-data";
import { ListsPage } from "./lists";

// Renders a whole page by calling its components. Each component keeps its hook state by its place in the page;
// an effect runs again when its dependencies change.
const hooks = vi.hoisted(() => {
  type Slot = { value?: unknown; deps?: unknown[]; cleanup?: unknown };
  const components = new Map<string, Slot[]>();
  let slots: Slot[] = [];
  let next = 0;
  return {
    enter(key: string) {
      slots = components.get(key) ?? [];
      components.set(key, slots);
      next = 0;
    },
    slot: () => slots[next++] ??= {},
    changed(slot: Slot, deps?: unknown[]) {
      const changed = !slot.deps || !deps || deps.some((value, index) => !Object.is(value, slot.deps![index]));
      slot.deps = deps;
      return changed;
    },
    unmount() {
      for (const { cleanup } of [...components.values()].flat()) {
        if (typeof cleanup === "function") {
          cleanup();
        }
      }
      components.clear();
    },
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
  const useEffect = (effect: () => unknown, deps?: unknown[]) => {
    const slot = hooks.slot();
    if (hooks.changed(slot, deps)) {
      if (typeof slot.cleanup === "function") {
        slot.cleanup();
      }
      slot.cleanup = effect();
    }
  };
  return {
    ...await original<typeof import("preact/hooks")>(),
    useMemo,
    useEffect,
    useLayoutEffect: useEffect,
    useRef: (current: unknown) => useMemo(() => ({ current }), []),
    useId: () => "id",
    useContext: () => stack.value[stack.value.length - 1]!.id,
  };
});
vi.mock("@preact/signals", async original => {
  const signals = await original<typeof import("@preact/signals")>();
  return {
    ...signals,
    useSignal: (value: unknown) => hooks.slot().value ??= signals.signal(value),
    useComputed: (compute: () => unknown) => hooks.slot().value ??= signals.computed(compute),
  };
});
// The option menu of a setting needs a real element.
vi.mock("../schema/renderer", () => ({ SpecForm: () => null }));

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
    hooks.enter(key);
    return render((type as (props: unknown) => unknown)(props), `${key}/${type.name}`);
  }
  return [{ type, props, children: render(props.children, key) }];
}

function elements(nodes: Rendered[]): Element[] {
  return nodes.flatMap(node => typeof node === "string" ? [] : [node, ...elements(node.children)]);
}

function textOf(node: Rendered): string {
  return typeof node === "string" ? node : node.children.map(textOf).join(" ");
}

type Pending = { request: string; answer: (status: number, body: unknown) => void };
let requests: Pending[] = [];
const text = settingsText();
const settled = () => new Promise(resolve => setTimeout(resolve, 0));
const busy = { error: { code: "busy", message: "Telegram is busy." } };
const list = (...ids: number[]) => ({ entries: ids.map(id => ({ id, added_at: 0 })), next: null, total: ids.length });
const admins = { admins: [
  { id: 71, name: "Lin", username: "" },
  { id: 72, name: "Joe", username: "" },
] };

beforeEach(() => {
  requests = [];
  resetStack([{ kind: "home" }, { kind: "chat", chatID: 1 }, { kind: "lists", chatID: 1, list: "managers" }]);
  vi.stubGlobal("requestAnimationFrame", () => 0);
  vi.stubGlobal("fetch", vi.fn((path: string, { method }: RequestInit) => new Promise(resolve => requests.push({
    request: `${method} ${path.replace("/api/v1/chats/1", "")}`,
    answer: (status, body) => resolve(Response.json(body, { status })),
  }))));
});
afterEach(() => {
  hooks.unmount();
  vi.unstubAllGlobals();
});

async function answer(request: string, status: number, body: unknown) {
  const index = requests.findIndex(pending => pending.request === request);
  expect(index, request).toBeGreaterThanOrEqual(0);
  requests.splice(index, 1)[0]!.answer(status, body);
  await settled();
}

function page() {
  const all = elements(render(h(ListsPage, { chatID: 1, list: "managers" })));
  const section = (header: string) => all.find(node => node.type === "section" && textOf(node).startsWith(header));
  const picker = section(text.chooseFromAdmins)!;
  const inPicker = elements([picker]);
  return {
    list: section(text.lists),
    picker: textOf(picker),
    add: (name: string) => inPicker.find(node => node.props["aria-label"] === text.addPeerLabel(name)),
    search: inPicker.find(node => node.type === "input"),
    retry: inPicker.find(node => node.type === "button" && textOf(node).trim() === text.retry),
    remove: (id: number) => all.find(node => node.props["aria-label"] === text.removePeerLabel(String(id))),
  };
}

const press = (element: Element | undefined) => (element!.props.onClick as () => void)();

async function openPage(...ids: number[]) {
  page();
  await answer("GET /managers", 200, list(...ids));
  await answer("GET /admins", 200, admins);
}

it("marks admins on the list and adds another at once", async () => {
  await openPage(71);
  expect(page().add("Lin")).toBeUndefined();
  expect(page().picker).toContain(text.added);
  press(page().add("Joe"));
  expect(page().add("Joe")!.props.disabled).toBe(true);
  await answer("PUT /managers/72", 200, { ok: true });
  // The new entry may be on a later page of the list.
  await answer("GET /managers", 200, { ...list(71), next: 71 });
  expect(page().add("Joe")).toBeUndefined();
  expect(requests).toHaveLength(0);
});

it("follows the whole list when someone else removed the person", async () => {
  await openPage();
  press(page().add("Joe"));
  await answer("PUT /managers/72", 200, { ok: true });
  await answer("GET /managers", 200, list());
  expect(page().add("Joe")).toBeDefined();
});

it("keeps an added person marked while the list cannot be reloaded", async () => {
  await openPage();
  press(page().add("Joe"));
  await answer("PUT /managers/72", 200, { ok: true });
  expect(page().add("Joe")).toBeUndefined();
  await answer("GET /managers", 503, busy);
  expect(page().add("Joe")).toBeUndefined();
});

it("offers a person again after removing them", async () => {
  await openPage();
  press(page().add("Joe"));
  await answer("PUT /managers/72", 200, { ok: true });
  await answer("GET /managers", 200, list(72));
  vi.spyOn(tg, "showPopup").mockResolvedValue(true);
  press(page().remove(72));
  await settled();
  await answer("DELETE /managers/72", 200, { ok: true });
  expect(page().add("Joe")).toBeDefined();
});

it("shows a failed add in the picker and lets the user try again", async () => {
  await openPage();
  press(page().add("Joe"));
  await answer("PUT /managers/72", 409, { error: { code: "limit_reached", message: "The list is full." } });
  expect(page().picker).toContain("The list is full.");
  expect(page().add("Joe")!.props.disabled).toBe(false);
  expect(requests).toHaveLength(0);
});

it("opens the claim page when adding is refused", async () => {
  await openPage();
  press(page().add("Joe"));
  await answer("PUT /managers/72", 403, { error: { code: "forbidden", message: "Access denied." } });
  expect(stack.value.map(({ page }) => page.kind)).toEqual(["home", "claim"]);
});

it.each([
  ["blacklist", ["GET /blacklist"]],
  ["operators", ["GET /operators", "GET /admins"]],
  ["managers", ["GET /managers", "GET /admins"]],
] as const)("asks for the admins only on allowlists: %s", (kind, expected) => {
  render(h(ListsPage, { chatID: 1, list: kind }));
  expect(requests.map(({ request }) => request).sort()).toEqual([...expected].sort());
});

it("searches the loaded admins", async () => {
  await openPage();
  const search = (value: string) => {
    (page().search!.props.onInput as (event: unknown) => void)({ currentTarget: { value } });
    return page();
  };
  expect(search("LIN").add("Joe")).toBeUndefined();
  expect(page().add("Lin")).toBeDefined();
  expect(search("nobody").picker).toContain(text.noMatchingAdmins);
  expect(requests).toHaveLength(0);
});

it("keeps the list usable when the admins fail to load, and loads them again on retry", async () => {
  page();
  await answer("GET /managers", 200, list(72));
  await answer("GET /admins", 503, busy);
  expect(page().picker).toContain("Telegram is busy.");
  expect(page().remove(72)!.props.disabled).toBe(false);
  press(page().retry);
  await answer("GET /admins", 200, admins);
  expect(page().add("Lin")).toBeDefined();
});

it("keeps an unsaved choice while the access allowlist is open", async () => {
  const spec = { feature: "access", title: "Access", groups: [], fields: [], values: { who: "owner" }, etag: "\"e1\"" };
  const form = signal(initialForm(spec));
  resetStack([{ kind: "home" }, { kind: "feature", chatID: 1, spec, form }]);
  const feature = () => elements(render(h(FeaturePage, { chatID: 1, spec, form })));
  feature();
  await answer("GET /managers", 200, list(71, 72));
  form.value = { ...form.value, edited: { who: "admins" } };
  const row = feature().find(node => node.type === "button" && textOf(node).includes(text.managers))!;
  expect(textOf(row)).toContain(text.peopleCount(2));
  press(row);
  expect(stack.value[2]!.page).toEqual({ kind: "lists", chatID: 1, list: "managers" });
  expect(unsaved.value).toBe(true);
  expect(stack.value[1]!.page).toMatchObject({ form: { value: { edited: { who: "admins" } } } });
});

it.each([
  ["with the saved values", 200, { etag: "\"e2\"", values: { who: "admins" } }, { etag: "\"e2\"", values: { who: "admins" } }],
  ["as it was after a value was refused", 422,
    { error: { code: "invalid", message: "Check the values." }, fields: { who: { code: "invalid_value", message: "Choose one." } } },
    { etag: "\"e1\"", values: { who: "owner" } }],
  ["from nothing after a conflict", 409, { error: { code: "conflict", message: "Someone else changed this." } }, undefined],
  ["from nothing when the save may have reached the server", 503, busy, undefined],
] as const)("brings the group page back %s", async (_name, status, body, saved) => {
  const spec = { feature: "guard", title: "Guard", groups: [], fields: [], values: { who: "owner" }, etag: "\"e1\"" };
  const form = signal({ ...initialForm(spec), edited: { who: "admins" } });
  const shown = { detail: { id: 1 }, settings: { schema_version: 1, specs: [spec] } } as unknown as ShownChat;
  resetStack([{ kind: "home" }, { kind: "chat", chatID: 1, shown }, { kind: "feature", chatID: 1, spec, form }]);
  let save = () => {};
  vi.spyOn(tg.mainButton, "onClick").mockImplementation(listener => {
    save = listener;
    return () => {};
  });
  render(h(FeaturePage, { chatID: 1, spec, form }));
  save();
  await answer("PUT /settings/guard", status, body);
  const chat = stack.value[1]!.page as { shown?: ShownChat };
  expect(chat.shown).toEqual(saved && { ...shown, settings: { schema_version: 1, specs: [{ ...spec, ...saved }] } });
});

it("shows a new language on the home page at once", async () => {
  const shown = { chats: [], shared: [], maintainer: false, language: "" } as const;
  resetStack([{ kind: "home", shown: { ...shown, chats: [], shared: [] } }, { kind: "language", current: "" }]);
  const choices = elements(render(h(LanguagePage, { current: "" }))).filter(node => node.type === "button");
  press(choices.find(node => textOf(node).includes("English")));
  await answer("PUT /api/v1/me/language", 200, { language: "en" });
  expect(stack.value.map(({ page }) => page)).toEqual([{ kind: "home", shown: { ...shown, language: "en" } }]);
  applyLanguage("");
});

it.each([
  ["and shows the result", false, [{ kind: "home" }, { kind: "deleted" }]],
  ["even if the user has moved on", true, [{ kind: "home" }, { kind: "myData" }, { kind: "privacy" }]],
])("forgets the home page once the data is deleted, %s", async (_name, hasMovedOn, pages) => {
  resetStack([{ kind: "home", shown: { chats: [], shared: [], maintainer: false } }, { kind: "myData" }]);
  vi.spyOn(tg, "showPopup").mockResolvedValue(true);
  press(elements(render(h(MyDataPage, {}))).find(node => node.type === "button" && textOf(node).includes(text.deleteMyData)));
  await settled();
  if (hasMovedOn) {
    go({ type: "push", page: { kind: "privacy" } }, stack.value[1]!.id);
  }
  await answer("POST /api/v1/me/delete", 200, { ok: true });
  expect(stack.value.map(({ page }) => page)).toEqual(pages);
});
