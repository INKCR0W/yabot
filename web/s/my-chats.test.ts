import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { applyLanguage, uiLanguage } from "./language";
import type { ChatEntry } from "./components/chat-list-cell";
import { copyTargets, starting, startMyChats } from "./my-chats";
import { expired } from "./store";

const chats = { chats: [], shared: [], maintainer: false };

beforeEach(() => {
  vi.stubGlobal("navigator", { language: "zh-CN" });
  applyLanguage("");
});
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

it("offers only other working groups as copy targets", () => {
  const chat = (id: number, state: ChatEntry["state"]): ChatEntry => ({ id, title: `Group ${id}`, type: "supergroup", state, guard_assigned: false });
  const chats = [chat(1, "active"), chat(2, "active"), chat(3, "degraded"), chat(4, "onboarding"), chat(5, "active")];
  expect(copyTargets(chats, 1).map(({ id }) => id)).toEqual([2, 5]);
  expect(copyTargets(chats.slice(0, 1), 1)).toEqual([]);
});
