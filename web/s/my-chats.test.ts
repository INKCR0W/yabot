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

it("applies the saved language before the app stops waiting", async () => {
  respond({ status: 200, body: { ...chats, language: "en" } });
  startMyChats(false);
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

it("hands the startup result to the home page when it is the first page and loads again afterwards", async () => {
  const fetchMock = respond(
    { status: 200, body: { ...chats, maintainer: true } },
    { status: 200, body: chats },
  );
  startMyChats(true);
  const first = await takeMyChats();
  expect(fetchMock).toHaveBeenCalledTimes(1);
  expect(first).toMatchObject({ ok: true, data: { maintainer: true } });

  const second = await takeMyChats();
  expect(fetchMock).toHaveBeenCalledTimes(2);
  expect(second).toMatchObject({ ok: true, data: { maintainer: false } });
});

it("loads the home page again when the app opened on a deeper page", async () => {
  const fetchMock = respond(
    { status: 200, body: { ...chats, language: "en", maintainer: true } },
    { status: 200, body: { ...chats, language: "en" } },
  );
  startMyChats(false);
  await vi.waitFor(() => expect(starting.value).toBe(false));
  expect(uiLanguage.value).toBe("en");

  const home = await takeMyChats();
  expect(fetchMock).toHaveBeenCalledTimes(2);
  expect(home).toMatchObject({ ok: true, data: { maintainer: false } });
});

it("lets the app go on in the Telegram language when the startup request fails", async () => {
  respond({ status: 503, body: { error: { code: "busy", message: "The server is busy. Try again later." } } });
  startMyChats(true);
  await vi.waitFor(() => expect(starting.value).toBe(false));
  expect(uiLanguage.value).toBe("zh");
  expect(expired.value).toBe(false);
  expect(await takeMyChats()).toMatchObject({ ok: false, status: 503 });
});
