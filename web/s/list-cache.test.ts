import { afterEach, expect, it, vi } from "vitest";
import {
  chatListKey, forgetLists, globalListKey, recallList, rememberNames, replaceFirstPage, storeFirstPage,
} from "./list-cache";
import type { ResolvedName } from "./names";
import { call, expired } from "./store";

afterEach(() => {
  forgetLists();
  expired.value = false;
  vi.unstubAllGlobals();
});

const page = { entries: [{ id: 1 }, { id: 2 }, { id: 3 }], next: null };
const names = new Map<number, ResolvedName>([
  [1, { name: "Ann", username: "ann", fresh: true }],
  [2, { name: "", username: "", fresh: true }],
  [9, { name: "Other", username: "", fresh: false }],
]);

function respond(status: number, code: string) {
  vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ error: { code, message: "x" } }), { status })));
}

it("keeps a loaded first page with the names found for its rows", () => {
  storeFirstPage(chatListKey(-1, "blacklist"), page);
  rememberNames(chatListKey(-1, "blacklist"), page, names);
  expect(recallList(chatListKey(-1, "blacklist"))).toEqual({ page, names: new Map([[1, { name: "Ann", username: "ann" }]]) });
  expect(recallList(chatListKey(-1, "operators"))).toBeUndefined();
});

it("never writes names or edits back to an entry that was forgotten or replaced", () => {
  const key = chatListKey(-1, "blacklist");
  rememberNames(key, page, names);
  replaceFirstPage(key, page, { ...page, entries: [] });
  expect(recallList(key)).toBeUndefined();
  storeFirstPage(key, page);
  forgetLists(-1);
  rememberNames(key, page, names);
  replaceFirstPage(key, page, { ...page, entries: [] });
  expect(recallList(key)).toBeUndefined();
  const newer = { ...page };
  storeFirstPage(key, newer);
  rememberNames(key, page, names);
  replaceFirstPage(key, page, { ...page, entries: [] });
  expect(recallList(key)).toEqual({ page: newer, names: new Map() });
  const edited = { ...newer, entries: [{ id: 1 }] };
  rememberNames(key, newer, names);
  replaceFirstPage(key, newer, edited);
  expect(recallList(key)).toEqual({ page: edited, names: new Map([[1, { name: "Ann", username: "ann" }]]) });
});

it("forgets one chat's lists or all of them", () => {
  for (const key of [chatListKey(-1, "blacklist"), chatListKey(-1, "applications"), chatListKey(-10, "blacklist"), globalListKey]) {
    storeFirstPage(key, page);
  }
  forgetLists(-1);
  expect(recallList(chatListKey(-1, "blacklist"))).toBeUndefined();
  expect(recallList(chatListKey(-1, "applications"))).toBeUndefined();
  expect(recallList(chatListKey(-10, "blacklist"))).toBeDefined();
  forgetLists();
  expect(recallList(globalListKey)).toBeUndefined();
});

it("forgets every list after a 401", async () => {
  storeFirstPage(globalListKey, page);
  respond(401, "unauthorized");
  await call("GET", "/api/v1/me/chats");
  expect(recallList(globalListKey)).toBeUndefined();
});

it("forgets a chat's lists after its 403 forbidden and the global list after any maintainer 403", async () => {
  const keys = [chatListKey(-1, "blacklist"), chatListKey(-1, "applications"), chatListKey(-10, "blacklist"), globalListKey];
  for (const key of keys) {
    storeFirstPage(key, page);
  }
  const kept = () => keys.map(key => recallList(key) !== undefined);
  respond(503, "busy");
  await call("GET", "/api/v1/chats/-1/blacklist");
  await call("GET", "/api/v1/maintainer/blacklist");
  respond(403, "bot_not_admin");
  await call("GET", "/api/v1/chats/-1/blacklist");
  respond(403, "forbidden");
  await call("GET", "/api/v1/me/chats");
  expect(kept()).toEqual([true, true, true, true]);
  await call("GET", "/api/v1/chats/-1/names?ids=1");
  expect(kept()).toEqual([false, false, true, true]);
  respond(403, "forbidden");
  await call("GET", "/api/v1/maintainer/announcements");
  expect(kept()).toEqual([false, false, true, false]);
});
