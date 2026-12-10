import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { APIResult } from "../shared/api";
import { createNames, namesPath, nameTimeoutMs } from "./names";
import type { NamesResponse } from "./names";

beforeEach(() => {
  vi.useFakeTimers();
});

// The request slot is shared across pages, so a test must not leave a request in flight for the next one.
const pending = new Set<(result: APIResult<NamesResponse>) => void>();

afterEach(async () => {
  for (const resolve of pending) {
    resolve({ ok: false, status: 0, code: "network", message: "Gone." });
  }
  pending.clear();
  await vi.runAllTimersAsync();
  vi.useRealTimers();
});

function server() {
  const calls: { ids: number[]; signal: AbortSignal; resolve: (result: APIResult<NamesResponse>) => void }[] = [];
  const fetch = (ids: number[], signal: AbortSignal) => new Promise<APIResult<NamesResponse>>(resolve => {
    pending.add(resolve);
    calls.push({ ids, signal, resolve: (result) => {
      pending.delete(resolve);
      resolve(result);
    } });
  });
  return { calls, fetch };
}

const named = (ids: number[]): APIResult<NamesResponse> => ({
  ok: true, status: 200, data: { names: ids.map(id => ({ id, name: id === 2 ? "" : `user ${id}`, username: id === 1 ? "one" : "" })) },
});

it("builds the request path", () => {
  expect(namesPath("/api/v1/chats/-1/names", [1, 22, 333])).toBe("/api/v1/chats/-1/names?ids=1,22,333");
});

it("merges rows that appear together into one request and asks for each ID once", async () => {
  const { calls, fetch } = server();
  const names = createNames(fetch);
  names.request(1);
  names.request(2);
  names.request(1);
  expect(calls).toHaveLength(0);
  await vi.advanceTimersByTimeAsync(100);
  expect(calls.map(call => call.ids)).toEqual([[1, 2]]);
  calls[0]!.resolve(named([1, 2]));
  await vi.runAllTimersAsync();
  expect(names.names.value.get(1)).toEqual({ name: "user 1", username: "one", fresh: true });
  expect(names.names.value.get(2)).toEqual({ name: "", username: "", fresh: true });
  names.request(2);
  await vi.runAllTimersAsync();
  expect(calls).toHaveLength(1);
});

it("sends at most 20 IDs per request and one request at a time", async () => {
  const { calls, fetch } = server();
  const names = createNames(fetch);
  for (let id = 1; id <= 45; id++) {
    names.request(id);
  }
  await vi.advanceTimersByTimeAsync(100);
  expect(calls.map(call => call.ids.length)).toEqual([20]);
  calls[0]!.resolve(named(calls[0]!.ids));
  await vi.advanceTimersByTimeAsync(0);
  expect(calls.map(call => call.ids.length)).toEqual([20, 20]);
  calls[1]!.resolve(named(calls[1]!.ids));
  await vi.runAllTimersAsync();
  expect(calls.map(call => call.ids)).toEqual([
    Array.from({ length: 20 }, (_, i) => i + 1),
    Array.from({ length: 20 }, (_, i) => i + 21),
    [41, 42, 43, 44, 45],
  ]);
});

it("shows the ID for every row of a failed or partial request without asking again", async () => {
  const { calls, fetch } = server();
  const names = createNames(fetch);
  names.request(5);
  names.request(6);
  await vi.advanceTimersByTimeAsync(100);
  calls[0]!.resolve({ ok: false, status: 429, code: "rate_limited", message: "Too many requests." });
  await vi.runAllTimersAsync();
  expect(names.names.value.get(5)).toEqual({ name: "", username: "", fresh: true });
  expect(names.names.value.get(6)).toEqual({ name: "", username: "", fresh: true });

  names.request(7);
  names.request(8);
  await vi.advanceTimersByTimeAsync(100);
  // An ID missing from the answer counts as unknown.
  calls[1]!.resolve(named([7]));
  await vi.runAllTimersAsync();
  expect(names.names.value.get(8)).toEqual({ name: "", username: "", fresh: true });
  names.request(5);
  await vi.runAllTimersAsync();
  expect(calls).toHaveLength(2);
});

it("shows known names until they are asked again", async () => {
  const { calls, fetch } = server();
  const names = createNames(fetch, new Map([[1, { name: "Ann", username: "" }], [3, { name: "Cy", username: "" }]]));
  expect(names.names.value.get(1)).toEqual({ name: "Ann", username: "", fresh: false });
  names.request(1);
  await vi.advanceTimersByTimeAsync(100);
  expect(calls.map(call => call.ids)).toEqual([[1]]);
  calls[0]!.resolve(named([1]));
  await vi.runAllTimersAsync();
  expect(names.names.value.get(1)).toEqual({ name: "user 1", username: "one", fresh: true });
  names.request(3);
  await vi.advanceTimersByTimeAsync(100);
  calls[1]!.resolve({ ok: false, status: 429, code: "rate_limited", message: "Too many requests." });
  await vi.runAllTimersAsync();
  // The kept name was only a placeholder; a failed request falls back to the ID.
  expect(names.names.value.get(3)).toEqual({ name: "", username: "", fresh: true });
});

it("ignores answers after dispose", async () => {
  const { calls, fetch } = server();
  const names = createNames(fetch);
  names.request(1);
  await vi.advanceTimersByTimeAsync(100);
  names.dispose();
  calls[0]!.resolve(named([1]));
  names.request(2);
  await vi.runAllTimersAsync();
  expect(names.names.value.size).toBe(0);
  expect(calls).toHaveLength(1);
});

it("waits for the request in flight before sending the next batch", async () => {
  const { calls, fetch } = server();
  const names = createNames(fetch);
  names.request(1);
  await vi.advanceTimersByTimeAsync(100);
  names.request(2);
  await vi.advanceTimersByTimeAsync(1000);
  expect(calls.map(call => call.ids)).toEqual([[1]]);
  calls[0]!.resolve(named([1]));
  await vi.advanceTimersByTimeAsync(0);
  expect(calls.map(call => call.ids)).toEqual([[1], [2]]);
  calls[1]!.resolve(named([2]));
  await vi.runAllTimersAsync();
});

it("batches rows that arrive within 100 ms and sends a later row in the next batch", async () => {
  const { calls, fetch } = server();
  const names = createNames(fetch);
  names.request(1);
  await vi.advanceTimersByTimeAsync(60);
  names.request(2);
  await vi.advanceTimersByTimeAsync(39);
  expect(calls).toHaveLength(0);
  await vi.advanceTimersByTimeAsync(1);
  names.request(3);
  expect(calls.map(call => call.ids)).toEqual([[1, 2]]);
  calls[0]!.resolve(named([1, 2]));
  await vi.runAllTimersAsync();
  expect(calls.map(call => call.ids)).toEqual([[1, 2], [3]]);
  calls[1]!.resolve(named([3]));
  await vi.runAllTimersAsync();
});

it("keeps one request in flight across pages and drops the answer for a page that was left", async () => {
  const { calls, fetch } = server();
  const lists = createNames(fetch);
  lists.request(1);
  await vi.advanceTimersByTimeAsync(100);
  lists.dispose();
  const applications = createNames(fetch);
  applications.request(3);
  await vi.advanceTimersByTimeAsync(1000);
  expect(calls.map(call => call.ids)).toEqual([[1]]);
  calls[0]!.resolve(named([1]));
  await vi.advanceTimersByTimeAsync(0);
  expect(lists.names.value.size).toBe(0);
  expect(calls.map(call => call.ids)).toEqual([[1], [3]]);
  calls[1]!.resolve(named([3]));
  await vi.runAllTimersAsync();
  expect(applications.names.value.get(3)?.name).toBe("user 3");
});

class FakeObserver {
  static current: FakeObserver | undefined;
  readonly watched = new Set<Element>();
  constructor(readonly callback: (entries: { target: Element; isIntersecting: boolean }[]) => void) {
    FakeObserver.current = this;
  }
  observe(element: Element) {
    this.watched.add(element);
  }
  unobserve(element: Element) {
    this.watched.delete(element);
  }
  disconnect() {
    this.watched.clear();
  }
}

it("asks only for rows that scroll into view", async () => {
  vi.stubGlobal("IntersectionObserver", FakeObserver);
  try {
    const { calls, fetch } = server();
    const names = createNames(fetch);
    const rows = [1, 2, 3].map(id => {
      const element = { dataset: {} } as HTMLElement;
      names.observe(element, id);
      return element;
    });
    const observer = FakeObserver.current!;
    expect(observer.watched.size).toBe(3);
    observer.callback([
      { target: rows[0]!, isIntersecting: true },
      { target: rows[1]!, isIntersecting: false },
      { target: rows[2]!, isIntersecting: true },
    ]);
    await vi.advanceTimersByTimeAsync(100);
    expect(calls.map(call => call.ids)).toEqual([[1, 3]]);
    expect([...observer.watched]).toEqual([rows[1]]);
    calls[0]!.resolve(named([1, 3]));
    await vi.runAllTimersAsync();
    names.dispose();
  } finally {
    vi.unstubAllGlobals();
  }
});

it("lets a row that arrives during a request wait out its batch window", async () => {
  const { calls, fetch } = server();
  const names = createNames(fetch);
  names.request(1);
  await vi.advanceTimersByTimeAsync(100);
  names.request(2);
  await vi.advanceTimersByTimeAsync(30);
  calls[0]!.resolve(named([1]));
  await vi.advanceTimersByTimeAsync(30);
  names.request(3);
  expect(calls.map(call => call.ids)).toEqual([[1]]);
  await vi.advanceTimersByTimeAsync(40);
  expect(calls.map(call => call.ids)).toEqual([[1], [2, 3]]);
});

it("passes the slot on past a page that left while waiting for it", async () => {
  const { calls, fetch } = server();
  const first = createNames(fetch);
  first.request(1);
  await vi.advanceTimersByTimeAsync(100);
  const left = createNames(fetch);
  left.request(2);
  await vi.advanceTimersByTimeAsync(100);
  left.dispose();
  const current = createNames(fetch);
  current.request(3);
  await vi.advanceTimersByTimeAsync(100);
  expect(calls.map(call => call.ids)).toEqual([[1]]);
  calls[0]!.resolve(named([1]));
  await vi.advanceTimersByTimeAsync(0);
  expect(calls.map(call => call.ids)).toEqual([[1], [3]]);
});

it("fixes a batch when its window ends and starts the next window for later rows", async () => {
  const { calls, fetch } = server();
  const names = createNames(fetch);
  names.request(1);
  await vi.advanceTimersByTimeAsync(100);
  names.request(2);
  await vi.advanceTimersByTimeAsync(100);
  names.request(3);
  await vi.advanceTimersByTimeAsync(30);
  calls[0]!.resolve(named([1]));
  await vi.advanceTimersByTimeAsync(0);
  expect(calls.map(call => call.ids)).toEqual([[1], [2]]);
  calls[1]!.resolve(named([2]));
  await vi.advanceTimersByTimeAsync(69);
  expect(calls.map(call => call.ids)).toEqual([[1], [2]]);
  await vi.advanceTimersByTimeAsync(1);
  expect(calls.map(call => call.ids)).toEqual([[1], [2], [3]]);
});

it("abandons a hung request after 10 seconds, shows the IDs and lets the next page ask", async () => {
  const { calls, fetch } = server();
  const left = createNames(fetch);
  left.request(1);
  await vi.advanceTimersByTimeAsync(100);
  const signal = calls[0]!.signal;
  const next = createNames(fetch);
  next.request(3);
  await vi.advanceTimersByTimeAsync(nameTimeoutMs - 1);
  expect(calls).toHaveLength(1);
  expect(signal.aborted).toBe(false);
  await vi.advanceTimersByTimeAsync(1);
  expect(signal.aborted).toBe(true);
  expect(left.names.value.get(1)).toEqual({ name: "", username: "", fresh: true });
  expect(calls.map(call => call.ids)).toEqual([[1], [3]]);
});

it("queues a page once for the slot however many of its batches wait", async () => {
  const { calls, fetch } = server();
  const first = createNames(fetch);
  first.request(1);
  await vi.advanceTimersByTimeAsync(100);
  first.request(2);
  await vi.advanceTimersByTimeAsync(100);
  first.request(3);
  await vi.advanceTimersByTimeAsync(100);
  const second = createNames(fetch);
  second.request(9);
  await vi.advanceTimersByTimeAsync(100);
  expect(calls.map(call => call.ids)).toEqual([[1]]);
  for (const at of [0, 1, 2]) {
    calls[at]!.resolve(named(calls[at]!.ids));
    await vi.advanceTimersByTimeAsync(0);
  }
  // Pages take turns: the second page goes before the first page's remaining batch.
  expect(calls.map(call => call.ids)).toEqual([[1], [2], [9], [3]]);
});
