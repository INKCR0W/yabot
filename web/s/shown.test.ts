import { expect, it } from "vitest";
import type { Page } from "./nav";
import { dataDeleted, languageSaved, settingsSaved } from "./shown";
import type { ShownChat } from "./shown";
import { resetStack, stack } from "./store";

const spec = (feature: string) => ({ feature, title: feature, groups: [], fields: [], values: { enabled: true }, etag: "\"e1\"" });
const chat = (chatID: number): ShownChat => ({
  detail: {
    id: chatID, title: "Group", state: "active", guard_assigned: true, blocked_total: 0, blocked_today: 0, verifying: 0, role: "owner", summaries: [],
  },
  settings: { schema_version: 1, specs: [spec("guard"), spec("ads")] },
  members: 40,
});
const shown = (index: number) => (stack.value[index]!.page as Extract<Page, { kind: "chat" }>).shown;

it("changes only the saved feature of the group", () => {
  resetStack([{ kind: "home" }, { kind: "chat", chatID: 1, shown: chat(1) }, { kind: "chat", chatID: 2, shown: chat(2) }]);
  settingsSaved(1, "guard", { etag: "\"e2\"", values: { enabled: false } });
  expect(shown(1)).toEqual({
    ...chat(1), settings: { schema_version: 1, specs: [{ ...spec("guard"), etag: "\"e2\"", values: { enabled: false } }, spec("ads")] },
  });
  expect(shown(2)).toEqual(chat(2));
  settingsSaved(1, "ads", undefined);
  expect(shown(1)).toBeUndefined();
  expect(shown(2)).toEqual(chat(2));
});

it("shows the new language on the home page", () => {
  resetStack([{ kind: "home", shown: { chats: [], shared: [], maintainer: false, language: "" } }, { kind: "language", current: "" }]);
  languageSaved("en");
  expect(stack.value[0]!.page).toEqual({ kind: "home", shown: { chats: [], shared: [], maintainer: false, language: "en" } });
});

it("starts the home and group pages over once data was deleted", () => {
  resetStack([{ kind: "home", shown: { chats: [], shared: [], maintainer: false } }, { kind: "chat", chatID: 1, shown: chat(1) }, { kind: "privacy" }]);
  const before = stack.value;
  dataDeleted();
  expect(stack.value.map(({ page }) => page)).toEqual([{ kind: "home" }, { kind: "chat", chatID: 1 }, { kind: "privacy" }]);
  expect(stack.value.map(({ id }, index) => id === before[index]!.id)).toEqual([false, false, true]);
});
