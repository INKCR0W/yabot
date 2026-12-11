import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { applyLanguage, uiLanguage } from "./language";
import { starting, startMyChats } from "./my-chats";
import { expired } from "./store";

const chats = { chats: [], maintainer: false };

beforeEach(() => vi.stubGlobal("navigator", { language: "zh-CN" }));
afterEach(() => {
  applyLanguage("");
  expired.value = false;
  vi.unstubAllGlobals();
});

function respond(...responses: { status: number; body: unknown }[]) {
  const fetchMock = vi.fn(async () => {
    const { status, body } = responses.shift() ?? { status: 200, body: chats };
    return Response.json(body, { status });
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

it("applies the saved language before the app stops waiting", async () => {
  respond({ status: 200, body: { ...chats, language: "en" } });
  startMyChats();
  expect(starting.value).toBe(true);
  const seen: string[] = [];
  const unsubscribe = starting.subscribe(value => {
    if (!value) {
      seen.push(uiLanguage.value);
    }
  });
  await vi.waitFor(() => expect(starting.value).toBe(false));
  unsubscribe();
  expect(seen).toEqual(["en"]);
});

it("lets the app go on in the Telegram language when the startup request fails", async () => {
  respond({ status: 503, body: { error: { code: "busy", message: "The server is busy. Try again later." } } });
  startMyChats();
  await vi.waitFor(() => expect(starting.value).toBe(false));
  expect(uiLanguage.value).toBe("zh");
  expect(expired.value).toBe(false);
});
