import { signal } from "@preact/signals";
import type { APIResult } from "../shared/api";
import type { Failure } from "./store";

type PagerOptions<P, C> = {
  // A null cursor asks for the first page.
  fetch: (cursor: C | null) => Promise<APIResult<P>>;
  append: (current: P, next: P) => P;
  // Whether the page may still load and act on results.
  active: () => boolean;
  // Returns true for a failure the page took care of; the pager state then stays as it is.
  handled: (failure: Failure) => boolean;
  // Data from an earlier visit, shown until the first page arrives.
  shown?: P;
  onFirstPage?: (page: P) => void;
};

// Loads a cursor-paged list one request at a time. A first page replaces what is shown, so a failed refresh keeps
// the shown data and reports refreshError; a failed later page reports moreError with the cursor to retry.
export function createPager<P, C>({ fetch, append, active, handled, shown, onFirstPage }: PagerOptions<P, C>) {
  const page = signal<P | undefined>(shown);
  const loading = signal<"first" | "more" | undefined>(undefined);
  const firstError = signal<string | undefined>(undefined);
  const refreshError = signal<string | undefined>(undefined);
  const moreError = signal<{ message: string; cursor: C } | undefined>(undefined);
  // A first-page refresh asked for while a later page loads; it runs once that load settles.
  let refreshAfter = false;

  async function load(cursor: C | null) {
    if (loading.value === "more" && cursor === null) {
      refreshAfter = true;
      return;
    }
    if (loading.value || !active()) {
      return;
    }
    loading.value = cursor === null ? "first" : "more";
    if (cursor === null) {
      firstError.value = undefined;
    } else {
      moreError.value = undefined;
    }
    const result = await fetch(cursor);
    loading.value = undefined;
    settle(cursor, result);
    if (refreshAfter) {
      refreshAfter = false;
      void load(null);
    }
  }

  function settle(cursor: C | null, result: APIResult<P>) {
    if (!active()) {
      return;
    }
    if (result.ok) {
      if (cursor === null) {
        page.value = result.data;
        refreshError.value = undefined;
        moreError.value = undefined;
        onFirstPage?.(result.data);
      } else if (page.value !== undefined) {
        page.value = append(page.value, result.data);
      }
      return;
    }
    if (handled(result)) {
      return;
    }
    if (cursor !== null) {
      moreError.value = { message: result.message, cursor };
    } else if (page.value !== undefined) {
      refreshError.value = result.message;
    } else {
      firstError.value = result.message;
    }
  }

  return { page, loading, firstError, refreshError, moreError, load };
}
