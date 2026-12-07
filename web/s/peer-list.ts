export type PeerListScope = "group" | "global";

export type Peer = { id: number; name: string; username: string };

export type PeerListEntry = Peer & { title?: string; added_at: number };

export type PeerListPage = { entries: PeerListEntry[]; next: number | null };

// The cursor a failed load used: null for the first page.
export type LoadFailure = { message: string; after: number | null };

export type PreviewPeer = Peer & { type?: "user" | "group" | "channel" };

export type PeerPreview = { kind: "ready"; peer: PreviewPeer } | { kind: "missing" } | { kind: "error"; message: string };

export type PeerRef = { kind: "id"; value: number } | { kind: "username"; value: string };

const maxPeerID = 2 ** 52 - 1;

export function parsePeerRef(input: string, scope: PeerListScope): PeerRef | undefined {
  const value = input.trim();
  if (scope === "global" && /^@[a-z\d_]+$/i.test(value)) {
    return { kind: "username", value };
  }
  if (!/^-?\d+$/.test(value)) {
    return undefined;
  }
  const id = Number(value);
  if (id === 0 || Math.abs(id) > maxPeerID || (scope === "group" && id < 0)) {
    return undefined;
  }
  return { kind: "id", value: id };
}

export function peerTitle({ id, name, username }: Peer): string {
  if (!name) {
    return String(id);
  }
  return username ? `${name} · @${username}` : name;
}

type RowCopy = {
  addedOn: (date: string) => string;
  peerGroup: string;
  peerUser: string;
};

export function formatPeerRow(entry: PeerListEntry, scope: PeerListScope, copy: RowCopy): { title: string; subtitle: string } {
  const date = new Date(entry.added_at * 1000);
  const monthDay = `${String(date.getMonth() + 1).padStart(2, "0")}-${String(date.getDate()).padStart(2, "0")}`;
  if (scope === "global" && entry.id < 0) {
    const details = entry.title ? [copy.peerGroup, entry.id, monthDay] : [copy.peerGroup, monthDay];
    return { title: entry.title || String(entry.id), subtitle: details.join(" · ") };
  }
  const details = scope === "global" ? [copy.peerUser] : [];
  if (entry.name) {
    details.push(String(entry.id));
  }
  details.push(scope === "global" ? monthDay : copy.addedOn(monthDay));
  return { title: peerTitle(entry), subtitle: details.join(" · ") };
}

// Telegram rejects a popup whose message is longer than 256 UTF-16 code units.
const maxPopupMessageLength = 256;

export function removalMessage(entry: PeerListEntry, removeTitle: (name: string) => string): string {
  const message = removeTitle(entry.title || entry.name || String(entry.id));
  return message.length <= maxPopupMessageLength ? message : removeTitle(String(entry.id));
}

// Adding waits for the preview so the user sees who is added. A numeric ID can still be added after
// "not found" or a preview error; an @name needs the resolved ID.
export function addablePeerID(ref: PeerRef | undefined, preview: PeerPreview | undefined): number | undefined {
  if (!ref || !preview) {
    return undefined;
  }
  if (ref.kind === "id") {
    return ref.value;
  }
  return preview.kind === "ready" ? preview.peer.id : undefined;
}

// A failed load retries exactly its own request; otherwise the next page is offered. undefined hides the cell.
export function moreCursor(next: number | null, failure: LoadFailure | undefined): number | null | undefined {
  if (failure) {
    return failure.after;
  }
  return next ?? undefined;
}
