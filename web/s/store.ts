import { computed, signal } from "@preact/signals";
import type { ReadonlySignal } from "@preact/signals";
import { createContext } from "preact";
import { useContext, useEffect, useLayoutEffect, useMemo } from "preact/hooks";
import { request } from "../shared/api";
import type { APIResult } from "../shared/api";
import { forgetLists, forgetOnAccessLoss } from "./list-cache";
import { navigate } from "./nav";
import type { Entry, NavAction, Page } from "./nav";

let lastID = 0;

export const stack = signal<readonly Entry[]>([]);
export const draft = signal<ReadonlySignal<boolean> | undefined>(undefined);
export const dirty = computed(() => draft.value?.value ?? false);
export const saving = signal(false);
export const expired = signal(false);

export function resetStack(pages: Page[]) {
  stack.value = pages.map(page => ({ id: ++lastID, page }));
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

// A 401 from an authenticated endpoint replaces the whole app with the reopen page; a 403 forgets the lists the
// caller may no longer see.
export async function call<T>(
  method: string, path: string, body?: unknown, headers?: HeadersInit, signal?: AbortSignal,
): Promise<APIResult<T>> {
  const result = await request<T>(method, path, body, headers, signal);
  if (!result.ok && result.status === 401) {
    forgetLists();
    expired.value = true;
  } else if (!result.ok && result.status === 403) {
    forgetOnAccessLoss(path, result.code);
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

// Starts loading at once; only the newest load may act on its result, and none after dispose. A failure for which handled returns true
// was taken care of by the page and leaves the state as it is. refresh keeps the current state on screen until its result arrives,
// and keeps loaded data when the refresh fails on the network or a server error. The first load is a refresh, so shown data
// stays up until it returns; checked turns true once a load succeeds, and shown data that was never checked gives way to
// any failure.
export function createLoad<T>(fetch: () => Promise<APIResult<T>>, handled?: (failure: Failure) => boolean, shown?: T) {
  const load = signal<Load<T>>(shown === undefined ? { status: "loading" } : { status: "ready", data: shown });
  const checked = signal(shown === undefined);
  let latest = 0;

  async function run(showLoading: boolean) {
    const id = ++latest;
    if (showLoading) {
      load.value = { status: "loading" };
    }
    const result = await fetch();
    if (id !== latest || (!result.ok && handled?.(result))) {
      return;
    }
    if (!result.ok && checked.value && load.value.status === "ready" && (result.status === 0 || result.status >= 500)) {
      return;
    }
    if (result.ok) {
      checked.value = true;
    }
    load.value = result.ok
      ? { status: "ready", data: result.data }
      : { status: "error", message: result.message, httpStatus: result.status };
  }

  const reload = () => run(true);
  const refresh = () => run(false);
  const dispose = () => {
    latest++;
  };
  void refresh();
  return { load, checked, reload, refresh, dispose };
}

// Shows first, then later once delayMs has passed; dispose stops the switch.
export function createDelayedText(first: string, later: string, delayMs: number) {
  const text = signal(first);
  const timer = setTimeout(() => {
    text.value = later;
  }, delayMs);
  return { text, dispose: () => clearTimeout(timer) };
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
export function useLoad<T>(fetch: () => Promise<APIResult<T>>, key: unknown, handled?: (failure: Failure) => boolean, shown?: T) {
  const loaded = useMemo(() => createLoad(fetch, handled, shown), [key]);
  useEffect(() => loaded.dispose, [loaded]);
  return loaded;
}
