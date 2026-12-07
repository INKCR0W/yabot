import { tg } from "./tg";

export type Language = "zh" | "en";

export function language(): Language {
  const code = tg.languageCode() || globalThis.navigator?.language || "";
  return code.toLowerCase().startsWith("zh") ? "zh" : "en";
}
