import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { request } from "./api";
import { language, setLanguagePreference } from "./lang";

beforeEach(() => vi.stubGlobal("navigator", { language: "zh-CN" }));
afterEach(() => {
  setLanguagePreference("");
  vi.unstubAllGlobals();
});

it("prefers the saved language and follows Telegram again once it is cleared", () => {
  expect(language()).toBe("zh");
  setLanguagePreference("en");
  expect(language()).toBe("en");
  setLanguagePreference("");
  expect(language()).toBe("zh");
});

it.each([undefined, null, "fr", "zh-Hans"])("follows Telegram for the saved value %s", (value) => {
  setLanguagePreference("en");
  setLanguagePreference(value);
  expect(language()).toBe("zh");
});

it("sends the saved language as Accept-Language", async () => {
  const fetchMock = vi.fn(async (_input: string, _init: RequestInit) => Response.json({ chats: [] }));
  vi.stubGlobal("fetch", fetchMock);
  setLanguagePreference("en");

  await request("GET", "/api/v1/me/chats");

  expect(new Headers(fetchMock.mock.calls[0]![1].headers).get("Accept-Language")).toBe("en");
});
