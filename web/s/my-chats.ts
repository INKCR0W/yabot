import { signal } from "@preact/signals";
import type { APIResult } from "../shared/api";
import type { ChatEntry } from "./components/chat-list-cell";
import { withLanguage } from "./language";
import type { LanguageChoice } from "./language";
import { call } from "./store";

export type MyChats = { chats: ChatEntry[]; maintainer: boolean; language?: LanguageChoice };

export function loadMyChats() {
  return call<MyChats>("GET", "/api/v1/me/chats").then(withLanguage);
}

let startup: Promise<APIResult<MyChats>> | undefined;

// True while the startup request is in flight; the app waits so the first page shows in the saved language.
export const starting = signal(false);

// Applies the saved language once at startup, whatever page the app opens on.
// The result is kept for the home page only when home is the first page shown;
// otherwise the user may change their chats before reaching it.
export function startMyChats(keepForHome: boolean) {
  starting.value = true;
  const result = loadMyChats();
  startup = keepForHome ? result : undefined;
  void result.then(() => {
    starting.value = false;
  });
}

// Returns the startup result once if it was kept for the home page; otherwise loads again.
export function takeMyChats() {
  const result = startup ?? loadMyChats();
  startup = undefined;
  return result;
}
