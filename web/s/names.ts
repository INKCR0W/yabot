import { signal } from "@preact/signals";
import type { APIResult } from "../shared/api";
import type { Peer, PeerName } from "./peer-list";

export type NamesResponse = { names: Peer[] };

const maxNameBatch = 20;

export function namesPath(base: string, ids: readonly number[]) {
  return `${base}?ids=${ids.join(",")}`;
}

// Rows that come near the view within this time share a request.
const batchDelayMs = 100;

// Names are looked up for rows up to this far outside the view, about two screens, so they are there when scrolled to.
const preloadMargin = "1200px 0px";

// A request still unanswered after this is aborted, so a hung one cannot hold up the page's later batches.
const nameTimeoutMs = 10_000;

// Requests each ID's name once, one request at a time per page. fetch must settle once its signal aborts. A failed
// or timed-out request, including 429, resolves its IDs as empty, so their rows show the ID. A resolved name is empty
// when the server had none.
export function createNames(fetch: (ids: number[], signal: AbortSignal) => Promise<APIResult<NamesResponse>>) {
  const names = signal<ReadonlyMap<number, PeerName>>(new Map());
  const requested = new Set<number>();
  // IDs not asked for yet, in order. A request takes as many as fit, so rows passed while another request runs
  // do not fall behind the scrolling.
  const waiting: number[] = [];
  let timer: ReturnType<typeof setTimeout> | undefined;
  let disposed = false;
  let observer: IntersectionObserver | undefined;
  let inFlight: AbortController | undefined;

  async function flush() {
    if (disposed || inFlight || waiting.length === 0) {
      return;
    }
    const ids = waiting.splice(0, maxNameBatch);
    const controller = new AbortController();
    inFlight = controller;
    // AbortSignal.timeout is missing from the oldest supported WebViews.
    const deadline = setTimeout(() => controller.abort(), nameTimeoutMs);
    const result = await fetch(ids, controller.signal);
    clearTimeout(deadline);
    inFlight = undefined;
    if (disposed) {
      return;
    }
    const found = new Map(result.ok ? result.data.names.map(peer => [peer.id, peer]) : []);
    const next = new Map(names.value);
    for (const id of ids) {
      const peer = found.get(id);
      next.set(id, { name: peer?.name ?? "", username: peer?.username ?? "" });
    }
    names.value = next;
    if (waiting.length >= maxNameBatch) {
      void flush();
    } else if (waiting.length > 0) {
      schedule();
    }
  }

  // A partial batch waits, which keeps steady scrolling near or below the server's request limit.
  function schedule() {
    timer ??= setTimeout(() => {
      timer = undefined;
      void flush();
    }, batchDelayMs);
  }

  function request(id: number) {
    if (disposed || requested.has(id)) {
      return;
    }
    requested.add(id);
    waiting.push(id);
    if (!inFlight) {
      schedule();
    }
  }

  // Requests the name once the element is in or near the view.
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
    }, { rootMargin: preloadMargin });
    (element as HTMLElement).dataset.peerId = String(id);
    observer.observe(element);
    return () => observer?.unobserve(element);
  }

  function dispose() {
    disposed = true;
    clearTimeout(timer);
    inFlight?.abort();
    observer?.disconnect();
  }

  return { names, request, observe, dispose };
}

export type Names = ReturnType<typeof createNames>;
