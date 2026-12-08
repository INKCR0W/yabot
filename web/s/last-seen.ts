import { language } from "../shared/lang";

type Seen = { lang: string; data: unknown };

const seen = new Map<number, Seen>();

// Keeps the last loaded group page so coming back shows it while it is checked again.
// Text from the backend is localized, so a different language starts over.
export function lastSeen<T>(chatID: number): T | undefined {
  const entry = seen.get(chatID);
  return entry?.lang === language() ? entry.data as T : undefined;
}

export function rememberChat(chatID: number, data: unknown) {
  seen.set(chatID, { lang: language(), data });
}

export function forgetChat(chatID: number) {
  seen.delete(chatID);
}
