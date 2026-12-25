import { computed, signal } from "@preact/signals";
import type { ReadonlySignal } from "@preact/signals";
import { createContext } from "preact";
import { useContext, useEffect, useLayoutEffect, useMemo } from "preact/hooks";
import { request } from "../shared/api";
import type { APIResult, RequestOptions } from "../shared/api";
import { navigate } from "./nav";
import type { Entry, NavAction, Page } from "./nav";
import { saveRequest } from "./patch";

let lastID = 0;

export const stack = signal<readonly Entry[]>([]);
export const draft = signal<ReadonlySignal<boolean> | undefined>(undefined);
export const dirty = computed(() => draft.value?.value ?? false);
// Also counts forms on pages below the top one, which closing the app would lose.
export const unsaved = computed(() => dirty.value
  || stack.value.some(({ page }) => page.kind === "feature" && saveRequest(page.form.value) !== undefined));
export const saving = signal(false);
export const expired = signal(false);
// Closes the sheet on screen; Telegram's Back button closes it before leaving the page.
export const closeSheet = signal<(() => void) | undefined>(undefined);

// Back closes an open sheet instead of leaving the page; reports whether it did.
export function closeOpenSheet(): boolean {
  const close = closeSheet.value;
  close?.();
  return close !== undefined;
}

export function newEntry(page: Page): Entry {
  return { id: ++lastID, page };
}

export function resetStack(pages: Page[]) {
  stack.value = pages.map(newEntry);
}

export function go(action: NavAction, origin: number) {
  stack.value = navigate(stack.value, action, ++lastID, origin);
}

export const EntryContext = createContext(0);

// Whether the page of this stack entry is still the one on screen.
export function isTop(origin: number) {
  return !expired.value && stack.value[stack.value.length - 1]?.id === origin;
}

// Navigation from a page is tied to its stack entry, so a response that arrives after the user left is ignored.
export function useNavigate() {
  const origin = useContext(EntryContext);
  return (action: NavAction) => go(action, origin);
}

export function useUnsavedChanges(changed: ReadonlySignal<boolean>) {
  useLayoutEffect(() => {
    draft.value = changed;
    return () => {
      if (draft.value === changed) {
        draft.value = undefined;
      }
    };
  }, [changed]);
}

// A 401 from an authenticated endpoint replaces the whole app with the reopen page.
export async function call<T>(
  method: string, path: string, body?: unknown, options?: RequestOptions,
): Promise<APIResult<T>> {
  const result = await request<T>(method, path, body, options);
  if (!result.ok && result.status === 401) {
    expired.value = true;
  }
  return result;
}

export function chatPath(chatID: number, suffix = "") {
  return `/api/v1/chats/${chatID}${suffix}`;
}

export type Load<T> =
  | { status: "loading" }
  | { status: "error"; message: string; httpStatus: number }
  | { status: "ready"; data: T };

export type Failure = Extract<APIResult<never>, { ok: false }>;

// Starts loading at once; only the newest load may act on its result, and nothing loads or acts after dispose. A failure for
// which handled returns true was taken care of by the page and leaves the state as it is. refresh keeps the current state on
// screen until its result arrives, and keeps loaded data when the refresh fails on the network or a server error. shown counts
// as loaded data.
export function createLoad<T>(fetch: () => Promise<APIResult<T>>, handled?: (failure: Failure) => boolean, shown?: T) {
  const load = signal<Load<T>>(shown === undefined ? { status: "loading" } : { status: "ready", data: shown });
  let latest = 0;
  let isDisposed = false;

  async function run(showLoading: boolean) {
    if (isDisposed) {
      return;
    }
    const id = ++latest;
    if (showLoading) {
      load.value = { status: "loading" };
    }
    const result = await fetch();
    if (isDisposed || id !== latest || (!result.ok && handled?.(result))) {
      return;
    }
    if (!result.ok && load.value.status === "ready" && (result.status === 0 || result.status >= 500)) {
      return;
    }
    load.value = result.ok
      ? { status: "ready", data: result.data }
      : { status: "error", message: result.message, httpStatus: result.status };
  }

  const reload = () => run(true);
  const refresh = () => run(false);
  const dispose = () => {
    isDisposed = true;
  };
  void refresh();
  return { load, reload, refresh, dispose };
}

// Turns true once delayMs has passed; dispose stops the timer.
export function createDelay(delayMs: number) {
  const passed = signal(false);
  const timer = setTimeout(() => {
    passed.value = true;
  }, delayMs);
  return { passed, dispose: () => clearTimeout(timer) };
}

// Counts from the first render of the component.
export function useDelay(delayMs: number) {
  const delay = useMemo(() => createDelay(delayMs), []);
  useEffect(() => delay.dispose, []);
  return delay.passed;
}

// A new key or an unmount drops the old load, so its late result cannot reach the page.
export function useLoad<T>(
  fetch: () => Promise<APIResult<T>>, key: unknown, handled?: (failure: Failure) => boolean, shown?: T,
) {
  const loaded = useMemo(() => createLoad(fetch, handled, shown), [key]);
  // A passive effect would be cleaned up only after the next paint, and a result may arrive before that.
  useLayoutEffect(() => loaded.dispose, [loaded]);
  return loaded;
}
