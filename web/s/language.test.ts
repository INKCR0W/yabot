import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { language } from "../shared/lang";
import { applyLanguage, deleteMyData, saveLanguage, uiLanguage, withLanguage } from "./language";
import type { LanguageChoice } from "./language";
import { call } from "./store";

beforeEach(() => vi.stubGlobal("navigator", { language: "zh-CN" }));
afterEach(() => {
  applyLanguage("");
  vi.unstubAllGlobals();
});

function respond(status: number, body: unknown) {
  const fetchMock = vi.fn(async (_input: string, _init: RequestInit) => Response.json(body, { status }));
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

it("switches to the saved language from the chat list", async () => {
  respond(200, { chats: [], maintainer: false, language: "en" });
  await call<{ language?: LanguageChoice }>("GET", "/api/v1/me/chats").then(withLanguage);
  expect(language()).toBe("en");
  expect(uiLanguage.value).toBe("en");
});

it("keeps the Telegram language when none is saved", async () => {
  applyLanguage("en");
  respond(200, { chats: [], maintainer: false, language: "" });
  await call<{ language?: LanguageChoice }>("GET", "/api/v1/me/chats").then(withLanguage);
  expect(uiLanguage.value).toBe("zh");
});

it("saves the choice and switches to the language the server confirms", async () => {
  const fetchMock = respond(200, { language: "en" });
  const result = await saveLanguage("en");

  expect(result.ok).toBe(true);
  const [input, init] = fetchMock.mock.calls[0]!;
  expect(input).toBe("/api/v1/me/language");
  expect(init.method).toBe("PUT");
  expect(init.body).toBe('{"language":"en"}');
  expect(uiLanguage.value).toBe("en");
});

it("keeps the current language and returns the server message when saving fails", async () => {
  applyLanguage("en");
  respond(503, { error: { code: "busy", message: "The server is busy. Try again later." } });
  const result = await saveLanguage("");

  expect(result).toMatchObject({ ok: false, status: 503, message: "The server is busy. Try again later." });
  expect(uiLanguage.value).toBe("en");
});

it("follows the Telegram language again after the data is deleted", async () => {
  applyLanguage("en");
  const fetchMock = respond(200, { ok: true });
  const result = await deleteMyData();

  expect(result.ok).toBe(true);
  const [input, init] = fetchMock.mock.calls[0]!;
  expect(input).toBe("/api/v1/me/delete");
  expect(init.method).toBe("POST");
  expect(uiLanguage.value).toBe("zh");
});

it("keeps the saved language when deleting the data fails", async () => {
  applyLanguage("en");
  respond(503, { error: { code: "busy", message: "The server is busy. Try again later." } });
  const result = await deleteMyData();

  expect(result.ok).toBe(false);
  expect(uiLanguage.value).toBe("en");
});
