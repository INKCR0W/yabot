import { signal } from "@preact/signals";
import type { APIResult } from "../shared/api";
import type { Peer, PeerName } from "./peer-list";

export type NamesResponse = { names: Peer[] };

// A resolved name is empty when the server had none. fresh marks names that arrived while the page was open.
export type ResolvedName = PeerName & { fresh: boolean };

export const maxNameBatch = 20;

export function namesPath(base: string, ids: readonly number[]) {
  return `${base}?ids=${ids.join(",")}`;
}

// Rows that enter the view within this time share a request.
const batchDelayMs = 100;

// A request still unanswered after this is abandoned, so a hung one cannot hold the shared slot.
export const nameTimeoutMs = 10_000;

const timedOut: APIResult<never> = { ok: false, status: 0, code: "timeout", message: "" };

// One name request at a time across all pages, so names never crowd out list requests under the per-user rate
// limit. Pages waiting for the slot are woken in order.
let slotTaken = false;
const waiting: (() => void)[] = [];

function releaseSlot() {
  slotTaken = false;
  waiting.shift()?.();
}

// Requests each ID's name once. A failed or timed-out request, including 429, resolves its IDs as empty, so their
// rows show the ID.
// Known names from the last visit show at once until they are asked again like the rest.
export function createNames(
  fetch: (ids: number[], signal: AbortSignal) => Promise<APIResult<NamesResponse>>,
  known?: ReadonlyMap<number, PeerName>,
) {
  const names = signal<ReadonlyMap<number, ResolvedName>>(
    new Map([...known ?? []].map(([id, name]) => [id, { ...name, fresh: false }])),
  );
  const requested = new Set<number>();
  // IDs whose batch window is still open, and batches whose window has ended, in order.
  let collecting: number[] = [];
  const batches: number[][] = [];
  let timer: ReturnType<typeof setTimeout> | undefined;
  let disposed = false;
  let observer: IntersectionObserver | undefined;

  async function flush() {
    if (disposed || batches.length === 0) {
      return;
    }
    if (slotTaken) {
      if (!waiting.includes(wake)) {
        waiting.push(wake);
      }
      return;
    }
    const ids = batches.shift()!;
    slotTaken = true;
    const controller = new AbortController();
    let deadline: ReturnType<typeof setTimeout> | undefined;
    const expired = new Promise<APIResult<NamesResponse>>(resolve => {
      deadline = setTimeout(() => {
        controller.abort();
        resolve(timedOut);
      }, nameTimeoutMs);
    });
    let result: APIResult<NamesResponse>;
    try {
      result = await Promise.race([fetch(ids, controller.signal), expired]);
    } finally {
      clearTimeout(deadline);
      releaseSlot();
    }
    if (disposed) {
      return;
    }
    const found = new Map(result.ok ? result.data.names.map(peer => [peer.id, peer]) : []);
    const next = new Map(names.value);
    for (const id of ids) {
      const peer = found.get(id);
      next.set(id, { name: peer?.name ?? "", username: peer?.username ?? "", fresh: true });
    }
    names.value = next;
    void flush();
  }

  function wake() {
    void flush();
  }

  function request(id: number) {
    if (disposed || requested.has(id)) {
      return;
    }
    requested.add(id);
    collecting.push(id);
    timer ??= setTimeout(() => {
      timer = undefined;
      for (let at = 0; at < collecting.length; at += maxNameBatch) {
        batches.push(collecting.slice(at, at + maxNameBatch));
      }
      collecting = [];
      void flush();
    }, batchDelayMs);
  }

  // Requests the name once the element scrolls into view.
  function observe(element: Element, id: number) {
    if (requested.has(id)) {
      return () => {};
    }
    if (typeof IntersectionObserver === "undefined") {
      request(id);
      return () => {};
    }
    observer ??= new IntersectionObserver((entries) => {
      for (const entry of entries) {
        if (entry.isIntersecting) {
          observer?.unobserve(entry.target);
          request(Number((entry.target as HTMLElement).dataset.peerId));
        }
      }
    });
    (element as HTMLElement).dataset.peerId = String(id);
    observer.observe(element);
    return () => observer?.unobserve(element);
  }

  function dispose() {
    disposed = true;
    clearTimeout(timer);
    const at = waiting.indexOf(wake);
    if (at >= 0) {
      waiting.splice(at, 1);
    }
    observer?.disconnect();
  }

  return { names, request, observe, dispose };
}

export type Names = ReturnType<typeof createNames>;
