import type { Signal } from "@preact/signals";
import type { LanguageChoice } from "./language";
import type { FormState } from "./patch";
import type { RenderedSpec } from "./schema/types";

export type ListKind = "blacklist" | "operators" | "managers";

export type Page =
  | { kind: "home" }
  | { kind: "chat"; chatID: number }
  // Only the top page is mounted, so form lives in the entry to outlast pages opened above it.
  | { kind: "feature"; chatID: number; spec: RenderedSpec; form: Signal<FormState> }
  | { kind: "copySettings"; chatID: number }
  | { kind: "lists"; chatID: number; list: ListKind }
  | { kind: "applications"; chatID: number; canEditSettings: boolean }
  | { kind: "claim"; chatID: number }
  | { kind: "purged" }
  | { kind: "myData" }
  | { kind: "language"; current: LanguageChoice }
  | { kind: "deleted" }
  | { kind: "privacy" }
  | { kind: "maintainer" }
  | { kind: "maintainerChats" }
  | { kind: "maintainerChatSettings"; group: { id: number; title: string } }
  | { kind: "globalBlacklist" }
  | { kind: "alerts" }
  | { kind: "updates" }
  | { kind: "announcements" };

export type Entry = { id: number; page: Page };

export type NavAction =
  | { type: "push"; page: Page }
  | { type: "pop" }
  | { type: "replace"; page: Page }
  // Replaces the chat page and everything above it with the claim page.
  | { type: "claim"; chatID: number }
  // Keeps only the root page, so back from a result page returns to the start.
  | { type: "finish"; page: Page };

// newID must never repeat, so a response for a page that was left cannot match a later page.
// The action is ignored, and the same stack returned, unless the origin entry is still on top.
export function navigate(stack: readonly Entry[], action: NavAction, newID: number, origin: number): readonly Entry[] {
  if (stack[stack.length - 1]?.id !== origin) {
    return stack;
  }
  const entry = (page: Page): Entry => ({ id: newID, page });
  switch (action.type) {
    case "push":
      return [...stack, entry(action.page)];
    case "pop":
      return stack.length > 1 ? stack.slice(0, -1) : stack;
    case "replace":
      return [...stack.slice(0, -1), entry(action.page)];
    case "claim": {
      const index = stack.findIndex(({ page }) => "chatID" in page && page.chatID === action.chatID);
      const kept = index < 0 ? stack : stack.slice(0, index);
      return [...kept, entry({ kind: "claim", chatID: action.chatID })];
    }
    case "finish":
      return stack.length > 0 ? [stack[0]!, entry(action.page)] : [entry(action.page)];
  }
}

export type BackDecision = "ignore" | "confirm" | "pop";

// While a save is in flight the request is already sent, so discarding is not a real choice until it settles.
export function backDecision({ saving, dirty }: { saving: boolean; dirty: boolean }): BackDecision {
  if (saving) {
    return "ignore";
  }
  return dirty ? "confirm" : "pop";
}

export function parseStartParam(value: string | undefined): number | undefined {
  const match = /^c(-?\d+)$/.exec(value ?? "");
  if (!match) {
    return undefined;
  }
  const chatID = Number(match[1]);
  return Number.isSafeInteger(chatID) && chatID !== 0 ? chatID : undefined;
}

export function initialPages(pathname: string, startParam: string | undefined): Page[] {
  if (/\/privacy\/?$/.test(pathname)) {
    return [{ kind: "privacy" }];
  }
  const chatID = parseStartParam(startParam);
  return chatID === undefined ? [{ kind: "home" }] : [{ kind: "home" }, { kind: "chat", chatID }];
}
