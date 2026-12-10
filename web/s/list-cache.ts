import type { ResolvedName } from "./names";
import type { PeerName } from "./peer-list";

export type CachedList<P> = { page: P; names: ReadonlyMap<number, PeerName> };

// The last first page of each list and the names shown with it, kept in memory for this session only.
const lists = new Map<string, CachedList<unknown>>();

export function chatListKey(chatID: number, list: string) {
  return `${chatID}/${list}`;
}

export const globalListKey = "global";

export function recallList<P>(key: string): CachedList<P> | undefined {
  return lists.get(key) as CachedList<P> | undefined;
}

// Only a first page that just loaded starts or replaces an entry; its names come later through rememberNames.
export function storeFirstPage(key: string, page: unknown) {
  lists.set(key, { page, names: new Map() });
}

// The entry keeps the names found for its rows; an ID without a name is asked again on the next visit. Only the
// entry still holding page is patched, so a page that was forgotten or replaced is never written back.
export function rememberNames(key: string, page: { entries: readonly { id: number }[] } | undefined,
  names: ReadonlyMap<number, ResolvedName>) {
  const entry = lists.get(key);
  if (!page || entry?.page !== page) {
    return;
  }
  const kept = new Map<number, PeerName>();
  for (const { id } of page.entries) {
    const name = names.get(id);
    if (name?.name) {
      kept.set(id, { name: name.name, username: name.username });
    }
  }
  lists.set(key, { page, names: kept });
}

// Swaps in an edited first page, under the same rule as rememberNames.
export function replaceFirstPage(key: string, page: unknown, edited: unknown) {
  const entry = lists.get(key);
  if (page !== undefined && entry?.page === page) {
    lists.set(key, { page: edited, names: entry.names });
  }
}

// Forgets one chat's lists, or every list when chatID is left out.
export function forgetLists(chatID?: number) {
  if (chatID === undefined) {
    lists.clear();
    return;
  }
  const prefix = `${chatID}/`;
  for (const key of [...lists.keys()]) {
    if (key.startsWith(prefix)) {
      lists.delete(key);
    }
  }
}

const chatPathPattern = /^\/api\/v1\/chats\/(-?\d+)(?:[/?]|$)/;

// Lost access drops what the lists remember: any maintainer 403 forgets the global blacklist, and a chat's 403
// forbidden forgets that chat's lists.
export function forgetOnAccessLoss(path: string, code: string) {
  if (path.startsWith("/api/v1/maintainer/")) {
    lists.delete(globalListKey);
    return;
  }
  const chat = chatPathPattern.exec(path);
  if (chat && code === "forbidden") {
    forgetLists(Number(chat[1]));
  }
}
