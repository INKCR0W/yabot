import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { applyLanguage, uiLanguage } from "./language";
import { starting, startMyChats, takeMyChats } from "./my-chats";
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

it("applies the saved language before any page asks for the chat list", async () => {
  respond({ status: 200, body: { ...chats, language: "en" } });
  startMyChats();
  expect(starting.value).toBe(true);
  await vi.waitFor(() => expect(starting.value).toBe(false));
  expect(uiLanguage.value).toBe("en");
});

it("hands the startup result to the first page and loads again afterwards", async () => {
  const fetchMock = respond(
    { status: 200, body: { ...chats, maintainer: true } },
    { status: 200, body: chats },
  );
  startMyChats();
  const first = await takeMyChats();
  expect(fetchMock).toHaveBeenCalledTimes(1);
  expect(first).toMatchObject({ ok: true, data: { maintainer: true } });

  const second = await takeMyChats();
  expect(fetchMock).toHaveBeenCalledTimes(2);
  expect(second).toMatchObject({ ok: true, data: { maintainer: false } });
});

it("lets the app go on in the Telegram language when the startup request fails", async () => {
  respond({ status: 503, body: { error: { code: "busy", message: "The server is busy. Try again later." } } });
  startMyChats();
  await vi.waitFor(() => expect(starting.value).toBe(false));
  expect(uiLanguage.value).toBe("zh");
  expect(expired.value).toBe(false);
  expect(await takeMyChats()).toMatchObject({ ok: false, status: 503 });
});
