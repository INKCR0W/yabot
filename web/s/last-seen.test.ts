import { afterEach, expect, it } from "vitest";
import { setLanguagePreference } from "../shared/lang";
import { forgetChat, lastSeen, rememberChat } from "./last-seen";

afterEach(() => {
  setLanguagePreference("");
  forgetChat(1);
});

it("returns the remembered page until it is forgotten", () => {
  rememberChat(1, { title: "a" });
  expect(lastSeen(1)).toEqual({ title: "a" });
  expect(lastSeen(2)).toBeUndefined();
  forgetChat(1);
  expect(lastSeen(1)).toBeUndefined();
});

it("ignores a page remembered in another language", () => {
  setLanguagePreference("zh");
  rememberChat(1, { title: "a" });
  setLanguagePreference("en");
  expect(lastSeen(1)).toBeUndefined();
  setLanguagePreference("zh");
  expect(lastSeen(1)).toEqual({ title: "a" });
});
