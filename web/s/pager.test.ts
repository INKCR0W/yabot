import { expect, it, vi } from "vitest";
import type { APIResult } from "../shared/api";
import { createPager } from "./pager";

type Page = { items: number[]; next: number | null };

function setup() {
  const calls: { cursor: number | null; resolve: (result: APIResult<Page>) => void }[] = [];
  let active = true;
  const handled = vi.fn(() => false);
  const pager = createPager<Page, number>({
    fetch: cursor => new Promise(resolve => calls.push({ cursor, resolve })),
    append: (current, next) => ({ items: [...current.items, ...next.items], next: next.next }),
    active: () => active,
    handled,
  });
  return { pager, calls, handled, leave: () => { active = false; } };
}

const ok = (items: number[], next: number | null): APIResult<Page> => ({ ok: true, status: 200, data: { items, next } });

// A pager whose first page has loaded; its later requests start at calls[1].
async function loaded(items: number[], next: number | null) {
  const state = setup();
  const first = state.pager.load(null);
  state.calls[0]!.resolve(ok(items, next));
  await first;
  return state;
}
const busy: APIResult<Page> = { ok: false, status: 503, code: "busy", message: "Busy." };

it("loads the first page, appends later pages and reports which load is running", async () => {
  const { pager, calls } = setup();
  const first = pager.load(null);
  expect(pager.loading.value).toBe("first");
  calls[0]!.resolve(ok([1], 1));
  await first;
  expect(pager.page.value).toEqual({ items: [1], next: 1 });
  const more = pager.load(1);
  expect(pager.loading.value).toBe("more");
  void pager.load(1);
  expect(calls).toHaveLength(2);
  calls[1]!.resolve(ok([2], null));
  await more;
  expect(pager.page.value).toEqual({ items: [1, 2], next: null });
  expect(pager.loading.value).toBeUndefined();
});

it("reports a failed first load with nothing shown", async () => {
  const { pager, calls } = setup();
  const load = pager.load(null);
  calls[0]!.resolve(busy);
  await load;
  expect(pager.firstError.value).toBe("Busy.");
  expect(pager.page.value).toBeUndefined();
});

it("keeps the loaded data when a refresh fails", async () => {
  const { pager, calls } = await loaded([9], null);
  let load = pager.load(null);
  calls[1]!.resolve(busy);
  await load;
  expect(pager.page.value).toEqual({ items: [9], next: null });
  expect(pager.refreshError.value).toBe("Busy.");
  expect(pager.firstError.value).toBeUndefined();
  load = pager.load(null);
  calls[2]!.resolve(ok([1, 2], null));
  await load;
  expect(pager.page.value).toEqual({ items: [1, 2], next: null });
  expect(pager.refreshError.value).toBeUndefined();
});

it("keeps loaded rows and the failed cursor when a later page fails", async () => {
  const { pager, calls } = await loaded([1], 1);
  let load = pager.load(1);
  calls[1]!.resolve(busy);
  await load;
  expect(pager.page.value).toEqual({ items: [1], next: 1 });
  expect(pager.moreError.value).toEqual({ message: "Busy.", cursor: 1 });
  load = pager.load(1);
  expect(pager.moreError.value).toBeUndefined();
  calls[2]!.resolve(ok([2], null));
  await load;
  expect(pager.page.value).toEqual({ items: [1, 2], next: null });
});

it("leaves handled failures and results after leaving the page alone", async () => {
  const { pager, calls, handled, leave } = setup();
  handled.mockReturnValue(true);
  let load = pager.load(null);
  calls[0]!.resolve(busy);
  await load;
  expect(pager.firstError.value).toBeUndefined();
  load = pager.load(null);
  leave();
  calls[1]!.resolve(ok([1], null));
  await load;
  expect(pager.page.value).toBeUndefined();
  void pager.load(null);
  expect(calls).toHaveLength(2);
});

it("refreshes the first page once after a later page settles when asked during it", async () => {
  const { pager, calls } = await loaded([1], 1);
  const more = pager.load(1);
  void pager.load(null);
  void pager.load(null);
  expect(calls.map(call => call.cursor)).toEqual([null, 1]);
  calls[1]!.resolve(ok([2], null));
  await more;
  expect(calls.map(call => call.cursor)).toEqual([null, 1, null]);
  expect(pager.loading.value).toBe("first");
  calls[2]!.resolve(ok([5], null));
  await vi.waitFor(() => expect(pager.page.value).toEqual({ items: [5], next: null }));
  expect(calls).toHaveLength(3);
});

it("ignores a failure that arrives after the page was left", async () => {
  const { pager, calls, handled, leave } = setup();
  const load = pager.load(null);
  leave();
  const forbidden: APIResult<Page> = { ok: false, status: 403, code: "forbidden", message: "Denied." };
  calls[0]!.resolve(forbidden);
  await load;
  expect(handled).not.toHaveBeenCalled();
  expect(pager.firstError.value).toBeUndefined();
});

it("clears a failed later page when a refresh brings a new first page", async () => {
  const { pager, calls } = await loaded([1], 1);
  const more = pager.load(1);
  calls[1]!.resolve(busy);
  await more;
  expect(pager.moreError.value).toEqual({ message: "Busy.", cursor: 1 });
  const refresh = pager.load(null);
  calls[2]!.resolve(ok([5], 7));
  await refresh;
  expect(pager.moreError.value).toBeUndefined();
  expect(pager.page.value).toEqual({ items: [5], next: 7 });
});

it("clears a later page that failed while a refresh waited for it", async () => {
  const { pager, calls } = await loaded([1], 1);
  const more = pager.load(1);
  void pager.load(null);
  calls[1]!.resolve(busy);
  await more;
  expect(pager.moreError.value).toEqual({ message: "Busy.", cursor: 1 });
  calls[2]!.resolve(ok([5], 7));
  await vi.waitFor(() => expect(pager.moreError.value).toBeUndefined());
  expect(pager.page.value).toEqual({ items: [5], next: 7 });
});
