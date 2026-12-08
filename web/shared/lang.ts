import { tg } from "./tg";

export type Language = "zh" | "en";

// The saved choice from the server; undefined follows Telegram.
let preference: Language | undefined;

export function language(): Language {
  if (preference) {
    return preference;
  }
  const code = tg.languageCode() || globalThis.navigator?.language || "";
  return code.toLowerCase().startsWith("zh") ? "zh" : "en";
}

export function syncDocumentLanguage() {
  globalThis.document?.documentElement.setAttribute("lang", language() === "zh" ? "zh-CN" : "en");
}

// Applies the language field of a server response: "zh" or "en" overrides Telegram, anything else follows it.
export function setLanguagePreference(value: unknown) {
  preference = value === "zh" || value === "en" ? value : undefined;
}
