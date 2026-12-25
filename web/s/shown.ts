import type { LanguageChoice } from "./language";
import type { SaveResponse } from "./patch";
import type { SettingsResponse } from "./schema/types";
import { newEntry, stack } from "./store";

export type ChatDetail = {
  id: number;
  title: string;
  state: "active" | "degraded";
  guard_assigned: boolean;
  blocked_total: number;
  blocked_today: number;
  verifying: number;
  // Missing when the server does not check for ads.
  ads_today?: number;
  role: "owner" | "manager";
  summaries: { feature: string; title: string; lines: string[] }[];
};
// settings is missing for a manager, who may not read them.
export type LoadedChat = { detail: ChatDetail; settings?: SettingsResponse };
export type ShownChat = LoadedChat & { members?: number };

// Opening the feature again right after coming back must not bring up the old values and etag. Without the saved ones, as
// after a conflict or a lost response, the group page starts from nothing.
export function settingsSaved(chatID: number, feature: string, saved: SaveResponse | undefined) {
  for (const { page } of stack.value) {
    if (page.kind !== "chat" || page.chatID !== chatID) {
      continue;
    }
    const settings = page.shown?.settings;
    page.shown = page.shown && settings && saved && {
      ...page.shown,
      settings: {
        ...settings,
        specs: settings.specs.map(spec => spec.feature === feature ? { ...spec, etag: saved.etag, values: saved.values } : spec),
      },
    };
  }
}

// The user may have left the page that asked for the deletion, and even be back on one of these. As new entries they start
// over, and answers from before the deletion no longer reach them. Call it after navigating, which needs the old entries.
export function dataDeleted() {
  stack.value = stack.value.map(entry => {
    const { page } = entry;
    return page.kind === "home" || page.kind === "chat" ? newEntry({ ...page, shown: undefined }) : entry;
  });
}

export function languageSaved(language: LanguageChoice) {
  for (const { page } of stack.value) {
    if (page.kind === "home" && page.shown) {
      page.shown = { ...page.shown, language };
    }
  }
}
