import { computed, signal } from "@preact/signals";
import { afterEach, expect, it, vi } from "vitest";
import { initialForm, saveRequest } from "./patch";
import type { APIResult } from "../shared/api";
import { call, closeOpenSheet, closeSheet, createDelay, createLoad, dirty, draft, expired, isTop, resetStack, stack, unsaved } from "./store";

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
  [503, { error: { code: "busy", message: "The server is busy. Try again later." } }],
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


type Chats = { chats: number[] };

function pending() {
  const calls: ((result: APIResult<Chats>) => void)[] = [];
  const fetch = () => new Promise<APIResult<Chats>>(resolve => calls.push(resolve));
  return { calls, fetch };
}

const settled = () => new Promise(resolve => setTimeout(resolve, 0));
const busy = { ok: false, status: 503, code: "busy", message: "The server is busy. Try again later." } as const;
const network = { ok: false, status: 0, code: "network", message: "Could not connect." } as const;

it("loads at once and shows the data", async () => {
  const { calls, fetch } = pending();
  const { load } = createLoad(fetch);
  expect(load.value).toEqual({ status: "loading" });
  expect(calls).toHaveLength(1);
  calls[0]!({ ok: true, status: 200, data: { chats: [1] } });
  await vi.waitFor(() => expect(load.value).toEqual({ status: "ready", data: { chats: [1] } }));
});

it("keeps the backend message of a failed load and loads again on retry", async () => {
  const { calls, fetch } = pending();
  const { load, reload } = createLoad(fetch);
  calls[0]!(busy);
  await vi.waitFor(() => expect(load.value).toEqual({ status: "error", message: busy.message, httpStatus: 503 }));
  void reload();
  expect(load.value).toEqual({ status: "loading" });
  calls[1]!({ ok: true, status: 200, data: { chats: [] } });
  await vi.waitFor(() => expect(load.value).toEqual({ status: "ready", data: { chats: [] } }));
});

const forbidden = { ok: false, status: 403, code: "forbidden", message: "Access denied." } as const;

it("leaves a failure the page handled to the page", async () => {
  const { calls, fetch } = pending();
  const handled = vi.fn(() => true);
  const { load } = createLoad(fetch, handled);
  calls[0]!(forbidden);
  await vi.waitFor(() => expect(handled).toHaveBeenCalledExactlyOnceWith(forbidden));
  expect(load.value).toEqual({ status: "loading" });
});

it("does not pass a late failure from an earlier load to the page", async () => {
  const { calls, fetch } = pending();
  const handled = vi.fn(() => true);
  const { load, refresh } = createLoad(fetch, handled);
  void refresh();
  calls[1]!({ ok: true, status: 200, data: { chats: [1] } });
  await vi.waitFor(() => expect(load.value).toEqual({ status: "ready", data: { chats: [1] } }));
  calls[0]!(forbidden);
  await settled();
  expect(handled).not.toHaveBeenCalled();
  expect(load.value).toEqual({ status: "ready", data: { chats: [1] } });
});

it("ignores a late result after dispose", async () => {
  const { calls, fetch } = pending();
  const handled = vi.fn(() => true);
  const { load, refresh, dispose } = createLoad(fetch, handled);
  void refresh();
  dispose();
  calls[0]!(forbidden);
  calls[1]!({ ok: true, status: 200, data: { chats: [1] } });
  await settled();
  expect(handled).not.toHaveBeenCalled();
  expect(load.value).toEqual({ status: "loading" });
});

it("ignores a late result from an earlier load", async () => {
  const { calls, fetch } = pending();
  const { load, reload } = createLoad(fetch);
  void reload();
  calls[1]!({ ok: true, status: 200, data: { chats: [2] } });
  await vi.waitFor(() => expect(load.value).toEqual({ status: "ready", data: { chats: [2] } }));
  calls[0]!(busy);
  await settled();
  expect(load.value).toEqual({ status: "ready", data: { chats: [2] } });
});

it("keeps the current data while refreshing and replaces it with the new result", async () => {
  const { calls, fetch } = pending();
  const { load, refresh } = createLoad(fetch);
  calls[0]!({ ok: true, status: 200, data: { chats: [1] } });
  await vi.waitFor(() => expect(load.value).toEqual({ status: "ready", data: { chats: [1] } }));
  void refresh();
  expect(calls).toHaveLength(2);
  expect(load.value).toEqual({ status: "ready", data: { chats: [1] } });
  calls[1]!({ ok: true, status: 200, data: { chats: [1, 2] } });
  await vi.waitFor(() => expect(load.value).toEqual({ status: "ready", data: { chats: [1, 2] } }));
});

it.each([
  ["a busy server", busy],
  ["a server error", { ok: false, status: 500, code: "internal", message: "Something went wrong." }],
  ["a network failure", network],
] as const)("keeps the loaded data when a refresh fails on %s", async (_name, failure) => {
  const { calls, fetch } = pending();
  const { load, refresh } = createLoad(fetch);
  calls[0]!({ ok: true, status: 200, data: { chats: [1] } });
  await vi.waitFor(() => expect(load.value).toEqual({ status: "ready", data: { chats: [1] } }));
  void refresh();
  calls[1]!(failure);
  await settled();
  expect(load.value).toEqual({ status: "ready", data: { chats: [1] } });
});

it("counts what the page last showed as loaded data", async () => {
  const { calls, fetch } = pending();
  const { load } = createLoad(fetch, undefined, { chats: [1] });
  expect(calls).toHaveLength(1);
  expect(load.value).toEqual({ status: "ready", data: { chats: [1] } });
  calls[0]!(network);
  await settled();
  expect(load.value).toEqual({ status: "ready", data: { chats: [1] } });
});

it("shows the error when a refresh finds the chat gone", async () => {
  const { calls, fetch } = pending();
  const { load, refresh } = createLoad(fetch);
  calls[0]!({ ok: true, status: 200, data: { chats: [1] } });
  await vi.waitFor(() => expect(load.value).toEqual({ status: "ready", data: { chats: [1] } }));
  void refresh();
  calls[1]!({ ok: false, status: 404, code: "not_found", message: "Not found." });
  await vi.waitFor(() => expect(load.value).toEqual({ status: "error", message: "Not found.", httpStatus: 404 }));
});

it("lets a refresh during the first load replace its result", async () => {
  const { calls, fetch } = pending();
  const { load, refresh } = createLoad(fetch);
  void refresh();
  expect(load.value).toEqual({ status: "loading" });
  calls[0]!({ ok: true, status: 200, data: { chats: [1] } });
  await settled();
  expect(load.value).toEqual({ status: "loading" });
  calls[1]!({ ok: true, status: 200, data: { chats: [1, 2] } });
  await vi.waitFor(() => expect(load.value).toEqual({ status: "ready", data: { chats: [1, 2] } }));
});

it.each([
  ["a busy server", busy],
  ["a network failure", network],
] as const)("shows the error when a refresh replacing the first load fails on %s", async (_name, failure) => {
  const { calls, fetch } = pending();
  const { load, refresh } = createLoad(fetch);
  void refresh();
  calls[1]!(failure);
  await vi.waitFor(() =>
    expect(load.value).toEqual({ status: "error", message: failure.message, httpStatus: failure.status }));
});

it("turns a delay on once its time has passed, unless disposed", () => {
  vi.useFakeTimers();
  try {
    const delay = createDelay(200);
    vi.advanceTimersByTime(199);
    expect(delay.passed.value).toBe(false);
    vi.advanceTimersByTime(1);
    expect(delay.passed.value).toBe(true);
    const stopped = createDelay(200);
    stopped.dispose();
    vi.advanceTimersByTime(500);
    expect(stopped.passed.value).toBe(false);
  } finally {
    vi.useRealTimers();
  }
});

it("treats no page as current once the session expired", () => {
  resetStack([{ kind: "home" }]);
  const top = stack.value[0]!.id;
  expect(isTop(top)).toBe(true);
  expired.value = true;
  expect(isTop(top)).toBe(false);
});

it("cancels a pending name lookup when the caller aborts", async () => {
  const aborted = vi.fn();
  vi.stubGlobal("fetch", (_: string, { signal }: RequestInit) => new Promise((_, reject) => {
    signal?.addEventListener("abort", () => {
      aborted();
      reject(new Error("aborted"));
    });
  }));
  const controller = new AbortController();
  const result = call("GET", "/api/v1/chats/-1/names?ids=1", undefined, { signal: controller.signal });
  controller.abort();
  expect(aborted).toHaveBeenCalledOnce();
  expect(await result).toMatchObject({ ok: false, status: 0, code: "network" });
});

it("lets Back close an open sheet before leaving the page", () => {
  expect(closeOpenSheet()).toBe(false);
  const close = vi.fn(() => { closeSheet.value = undefined; });
  closeSheet.value = close;
  expect(closeOpenSheet()).toBe(true);
  expect(close).toHaveBeenCalledOnce();
  expect(closeOpenSheet()).toBe(false);
});

it("counts an edited form below the top page as unsaved without making Back ask", () => {
  const form = signal(initialForm({ etag: "\"e1\"", values: { enabled: true } }));
  const spec = { feature: "commands", title: "Commands", groups: [], fields: [], values: { enabled: true }, etag: "\"e1\"" };
  resetStack([{ kind: "home" }, { kind: "feature", chatID: 1, spec, form }, { kind: "lists", chatID: 1, list: "operators" }]);
  expect(unsaved.value).toBe(false);
  form.value = { ...form.value, edited: { enabled: false } };
  expect(unsaved.value).toBe(true);
  expect(dirty.value).toBe(false);
  resetStack([{ kind: "home" }]);
  expect(unsaved.value).toBe(false);
});
