import type { Signal } from "@preact/signals";
import type { ApplicationFilter } from "./applications";
import type { LanguageChoice } from "./language";
import type { MyChats } from "./my-chats";
import type { FormState } from "./patch";
import type { RenderedSpec } from "./schema/types";
import type { ShownChat } from "./shown";

export type ListKind = "blacklist" | "operators" | "managers";

// Only the top page is mounted. What must outlast the pages opened above it lives in its entry: shown is what the page last
// showed, so that coming back shows it while it loads again.
export type Page =
  | { kind: "home"; shown?: MyChats }
  | { kind: "chat"; chatID: number; shown?: ShownChat }
  | { kind: "feature"; chatID: number; spec: RenderedSpec; form: Signal<FormState> }
  // titles names the settings that are copied.
  | { kind: "copySettings"; chatID: number; titles: string[] }
  | { kind: "lists"; chatID: number; list: ListKind }
  | { kind: "applications"; chatID: number; canEditSettings: boolean; filter?: ApplicationFilter }
  | { kind: "ads"; chatID: number }
  | { kind: "claim"; chatID: number }
  | { kind: "purged" }
  | { kind: "myData" }
  | { kind: "language"; current: LanguageChoice }
  | { kind: "deleted" }
  | { kind: "privacy" }
  | { kind: "maintainer"; hasClassifier: boolean }
  | { kind: "maintainerChats" }
  | { kind: "maintainerChatSettings"; group: { id: number; title: string } }
  | { kind: "globalBlacklist" }
  | { kind: "alerts" }
  | { kind: "updates" }
  | { kind: "classifier" }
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

// "c<chat ID>" opens the group; "m<chat ID>" opens its missed join requests.
export function parseStartParam(value: string | undefined): { chatID: number; missed: boolean } | undefined {
  const match = /^([cm])(-?\d+)$/.exec(value ?? "");
  if (!match) {
    return undefined;
  }
  const chatID = Number(match[2]);
  return Number.isSafeInteger(chatID) && chatID !== 0 ? { chatID, missed: match[1] === "m" } : undefined;
}

export function initialPages(pathname: string, startParam: string | undefined): Page[] {
  if (/\/privacy\/?$/.test(pathname)) {
    return [{ kind: "privacy" }];
  }
  const start = parseStartParam(startParam);
  if (!start) {
    return [{ kind: "home" }];
  }
  const { chatID, missed } = start;
  const pages: Page[] = [{ kind: "home" }, { kind: "chat", chatID }];
  if (missed) {
    // The viewer's role is unknown here, so the hint about changing settings is left out.
    pages.push({ kind: "applications", chatID, canEditSettings: false, filter: "missed" });
  }
  return pages;
}
