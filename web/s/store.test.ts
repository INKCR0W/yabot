import { computed, signal } from "@preact/signals";
import { afterEach, expect, it, vi } from "vitest";
import { initialForm, saveRequest } from "./patch";
import { beginDeleteMyData, beginPurge, call, dirty, draft, endDeleteMyData, endPurge, expired } from "./store";

afterEach(() => {
  vi.unstubAllGlobals();
  expired.value = false;
  draft.value = undefined;
});

function respond(status: number, body: unknown) {
  vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify(body), { status })));
}

it("shows the reopen page after a 401", async () => {
  respond(401, { error: { code: "unauthorized", message: "Authentication failed." } });
  const result = await call("GET", "/api/v1/me/chats");
  expect(result.ok).toBe(false);
  expect(expired.value).toBe(true);
});

it.each([
  [200, { chats: [] }],
  [403, { error: { code: "forbidden", message: "Access denied." } }],
  [503, { error: { code: "busy", message: "The server is busy." } }],
])("keeps the app after a %i", async (status, body) => {
  respond(status, body);
  await call("GET", "/api/v1/me/chats");
  expect(expired.value).toBe(false);
});

it("reads unsaved changes from the registered draft at once", () => {
  expect(dirty.value).toBe(false);
  const form = signal(initialForm({ etag: "\"e1\"", values: { enabled: true } }));
  draft.value = computed(() => saveRequest(form.value) !== undefined);
  expect(dirty.value).toBe(false);
  form.value = { ...form.value, edited: { enabled: false } };
  expect(dirty.value).toBe(true);
  form.value = { ...form.value, edited: { enabled: true } };
  expect(dirty.value).toBe(false);
});

it("allows one purge in flight per chat", () => {
  expect(beginPurge(-100)).toBe(true);
  expect(beginPurge(-100)).toBe(false);
  expect(beginPurge(-200)).toBe(true);
  endPurge(-100);
  expect(beginPurge(-100)).toBe(true);
  endPurge(-100);
  endPurge(-200);
});

it("allows one personal data deletion in flight", () => {
  expect(beginDeleteMyData()).toBe(true);
  expect(beginDeleteMyData()).toBe(false);
  endDeleteMyData();
  expect(beginDeleteMyData()).toBe(true);
  endDeleteMyData();
});
