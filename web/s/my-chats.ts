import { signal } from "@preact/signals";
import type { ChatEntry } from "./components/chat-list-cell";
import { withLanguage } from "./language";
import type { LanguageChoice } from "./language";
import type { DailyStats } from "./stats";
import { call } from "./store";

export type MyChats = {
  chats: ChatEntry[];
  // Groups of other owners that the user may manage.
  shared: ChatEntry[];
  maintainer: boolean;
  classifier?: boolean;
  language?: LanguageChoice;
  stats?: { days: DailyStats[] };
};

export function loadMyChats() {
  return call<MyChats>("GET", "/api/v1/me/chats").then(withLanguage);
}

// The other groups that settings can be copied to.
export function copyTargets(chats: readonly ChatEntry[], sourceID: number): ChatEntry[] {
  return chats.filter(chat => chat.id !== sourceID && chat.state === "active");
}

// True while the startup request is in flight; the app waits so the first page shows in the saved language.
export const starting = signal(false);

// Applies the saved language once at startup, whatever page the app opens on.
export function startMyChats() {
  starting.value = true;
  void loadMyChats().then(() => {
    starting.value = false;
  });
}
