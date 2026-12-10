import { signal } from "@preact/signals";
import type { APIResult } from "../shared/api";
import { language, setLanguagePreference, syncDocumentLanguage } from "../shared/lang";
import { forgetLists } from "./list-cache";
import { call } from "./store";
import type { SettingsText } from "./text";

// "" follows Telegram.
export type LanguageChoice = "" | "zh" | "en";

export const languageChoices: readonly LanguageChoice[] = ["", "zh", "en"];

// The app reads this while rendering, so every page renders again when the language changes.
export const uiLanguage = signal(language());

export function applyLanguage(value: unknown) {
  setLanguagePreference(value);
  syncDocumentLanguage();
  uiLanguage.value = language();
}

// Applies the saved language that a successful response carries.
export function withLanguage<T extends { language?: LanguageChoice }>(result: APIResult<T>): APIResult<T> {
  if (result.ok) {
    applyLanguage(result.data.language);
  }
  return result;
}

export async function saveLanguage(choice: LanguageChoice) {
  return withLanguage(await call<{ language: LanguageChoice }>("PUT", "/api/v1/me/language", { language: choice }));
}

// Deleting the data also clears the saved language, so the app follows Telegram again.
export async function deleteMyData() {
  const result = await call("POST", "/api/v1/me/delete", { confirm: true });
  if (result.ok) {
    applyLanguage("");
    forgetLists();
  }
  return result;
}

export function choiceLabel(choice: LanguageChoice, text: SettingsText) {
  switch (choice) {
    case "zh":
      return "中文";
    case "en":
      return "English";
    default:
      return text.followTelegram;
  }
}
