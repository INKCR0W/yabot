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
export function startMyChats() {
  starting.value = true;
  startup = loadMyChats();
  void startup.then(() => {
    starting.value = false;
  });
}

// The first call returns the startup result; later calls load again.
export function takeMyChats() {
  const result = startup ?? loadMyChats();
  startup = undefined;
  return result;
}
