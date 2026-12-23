import { expect, it } from "vitest";
import { backDecision, initialPages, navigate, parseStartParam } from "./nav";
import type { BackDecision, Entry, NavAction, Page } from "./nav";

const home: Entry = { id: 1, page: { kind: "home" } };
const chat: Entry = { id: 2, page: { kind: "chat", chatID: -100 } };
const lists: Entry = { id: 3, page: { kind: "lists", chatID: -100, list: "blacklist" } };
const added = (page: Page): Entry => ({ id: 9, page });

it.each([
  ["push adds a page", [home], { type: "push", page: chat.page }, [home, added(chat.page)]],
  ["pop removes the top page", [home, chat], { type: "pop" }, [home]],
  ["pop keeps the root page", [home], { type: "pop" }, [home]],
  ["replace swaps the top page", [home, chat], { type: "replace", page: { kind: "myData" } }, [home, added({ kind: "myData" })]],
  ["claim replaces the chat page and its sub-pages", [home, chat, lists], { type: "claim", chatID: -100 },
    [home, added({ kind: "claim", chatID: -100 })]],
  ["claim is pushed when the chat is not open", [home], { type: "claim", chatID: -7 },
    [home, added({ kind: "claim", chatID: -7 })]],
  ["finish keeps only the root page", [home, chat, lists], { type: "finish", page: { kind: "purged" } },
    [home, added({ kind: "purged" })]],
] satisfies [string, Entry[], NavAction, Entry[]][])("%s", (_name, stack, action, expected) => {
  const before = structuredClone(stack);
  expect(navigate(stack, action, 9, stack[stack.length - 1]!.id)).toEqual(expected);
  expect(stack).toEqual(before);
});

it("applies an action from the page on top", () => {
  expect(navigate([home, chat], { type: "claim", chatID: -100 }, 9, 2)).toEqual([home, added({ kind: "claim", chatID: -100 })]);
});

it.each([
  ["the origin was popped", [home], 2],
  ["the origin is below the top", [home, chat, lists], 2],
  ["a later page reuses the same kind", [home, { id: 4, page: chat.page }], 2],
] satisfies [string, Entry[], number][])("keeps the same stack when %s", (_name, stack, origin) => {
  expect(navigate(stack, { type: "claim", chatID: -100 }, 9, origin)).toBe(stack);
});

it.each([
  ["c-1001234567890", { chatID: -1001234567890, missed: false }],
  ["c42", { chatID: 42, missed: false }],
  ["m-1001234567890", { chatID: -1001234567890, missed: true }],
  ["m", undefined],
  ["cm-100", undefined],
  ["c0", undefined],
  ["c", undefined],
  ["x-100", undefined],
  ["c-100abc", undefined],
  ["c99999999999999999999", undefined],
  [undefined, undefined],
])("parses start_param %j", (value, expected) => {
  expect(parseStartParam(value)).toEqual(expected);
});

it.each([
  ["/s/privacy", "c-100", [{ kind: "privacy" }]],
  ["/s/privacy/", undefined, [{ kind: "privacy" }]],
  ["/s/", undefined, [home.page]],
  ["/s/", "c-100", [home.page, chat.page]],
  ["/s/", "m-100", [home.page, chat.page, { kind: "applications", chatID: -100, canEditSettings: false, filter: "missed" }]],
  ["/s/", "bogus", [home.page]],
] satisfies [string, string | undefined, Page[]][])("starts %s with start_param %j", (path, startParam, expected) => {
  expect(initialPages(path, startParam)).toEqual(expected);
});

it.each([
  [{ saving: true, dirty: true }, "ignore"],
  [{ saving: true, dirty: false }, "ignore"],
  [{ saving: false, dirty: true }, "confirm"],
  [{ saving: false, dirty: false }, "pop"],
] satisfies [{ saving: boolean; dirty: boolean }, BackDecision][])("decides back for %j", (state, expected) => {
  expect(backDecision(state)).toBe(expected);
});
