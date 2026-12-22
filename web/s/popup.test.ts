import { expect, it } from "vitest";
import { fitPopupTitle } from "./popup";
import { settingsText } from "./text";

const title = (name: string) => `Ban ${name}?`;

it("keeps a name that fits", () => {
  expect(fitPopupTitle(title, "x".repeat(59))).toBe(`Ban ${"x".repeat(59)}?`);
});

it("shortens a longer name without splitting a character", () => {
  expect(fitPopupTitle(title, "x".repeat(60))).toBe(`Ban ${"x".repeat(58)}…?`);
  expect(fitPopupTitle(title, "😀".repeat(40))).toBe(`Ban ${"😀".repeat(29)}…?`);
});

it("fits every confirmation title and message for the longest group title", () => {
  for (const lang of ["zh", "en"] as const) {
    const text = settingsText(lang);
    for (const confirmation of [text.copyConfirmTitle, text.banTitle]) {
      expect(fitPopupTitle(confirmation, "x".repeat(255)).length).toBeLessThanOrEqual(64);
    }
    for (const message of [text.copyConfirmMessage, text.banMessage]) {
      expect(message.length).toBeLessThanOrEqual(256);
    }
  }
});
