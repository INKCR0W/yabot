import { computed, signal } from "@preact/signals";
import type { Signal } from "@preact/signals";
import { createContext } from "preact";
import { useContext } from "preact/hooks";
import { request } from "../shared/api";
import type { APIResult } from "../shared/api";
import { navigate } from "./nav";
import type { Entry, NavAction, Page } from "./nav";
import { saveRequest } from "./patch";
import type { FormState } from "./patch";

let lastID = 0;

export const stack = signal<readonly Entry[]>([]);
// The open settings form registers its draft here, so unsaved changes are read from the draft itself.
export const draft = signal<Signal<FormState> | undefined>(undefined);
export const dirty = computed(() => {
  const form = draft.value?.value;
  return form !== undefined && saveRequest(form) !== undefined;
});
export const saving = signal(false);
export const expired = signal(false);
export const purgingChats = signal<ReadonlySet<number>>(new Set());
export const deletingMyData = signal(false);

export function resetStack(pages: Page[]) {
  stack.value = pages.map(page => ({ id: ++lastID, page }));
}

export function go(action: NavAction, origin: number) {
  stack.value = navigate(stack.value, action, ++lastID, origin);
}

export const EntryContext = createContext(0);

// Navigation from a page is tied to its stack entry, so a response that arrives after the user left is ignored.
export function useNavigate() {
  const origin = useContext(EntryContext);
  return (action: NavAction) => go(action, origin);
}

// Returns false when a purge for the chat is already in flight; the caller must not send another.
export function beginPurge(chatID: number): boolean {
  if (purgingChats.value.has(chatID)) {
    return false;
  }
  purgingChats.value = new Set(purgingChats.value).add(chatID);
  return true;
}

export function endPurge(chatID: number) {
  const next = new Set(purgingChats.value);
  next.delete(chatID);
  purgingChats.value = next;
}

// Returns false when a deletion is already in flight; the caller must not send another.
export function beginDeleteMyData(): boolean {
  if (deletingMyData.value) {
    return false;
  }
  deletingMyData.value = true;
  return true;
}

export function endDeleteMyData() {
  deletingMyData.value = false;
}

// A 401 from an authenticated endpoint replaces the whole app with the reopen page.
export async function call<T>(method: string, path: string, body?: unknown, headers?: HeadersInit): Promise<APIResult<T>> {
  const result = await request<T>(method, path, body, headers);
  if (!result.ok && result.status === 401) {
    expired.value = true;
  }
  return result;
}

export function chatPath(chatID: number, suffix = "") {
  return `/api/v1/chats/${chatID}${suffix}`;
}
