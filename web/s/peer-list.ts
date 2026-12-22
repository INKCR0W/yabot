export type PeerListScope = "group" | "global";

export type PeerName = { name: string; username: string };

export type Peer = PeerName & { id: number };

// Names are looked up separately; title is the group title of a global blacklist entry.
export type PeerListEntry = { id: number; title?: string; added_at: number };

export type PeerListPage = { entries: PeerListEntry[]; next: number | null };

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

// Matches part of the name, the @username or the ID.
export function filterAdmins(admins: readonly Peer[], query: string): Peer[] {
  const wanted = query.trim().toLowerCase();
  return admins.filter(({ id, name, username }) =>
    [name, username && `@${username}`, String(id)].some(value => value.toLowerCase().includes(wanted)));
}

type RowCopy = {
  addedOn: (date: string) => string;
  peerGroup: string;
  peerUser: string;
};

// Groups in the global blacklist show their stored title; every other row shows a name looked up separately.
export function needsName(entry: PeerListEntry, scope: PeerListScope): boolean {
  return scope === "group" || entry.id > 0;
}

// title is set only for rows that need no name. The subtitle repeats the ID only when named, since the title shows
// the ID otherwise.
export function formatPeerRow(entry: PeerListEntry, scope: PeerListScope, copy: RowCopy, named: boolean): { title?: string; subtitle: string } {
  const date = new Date(entry.added_at * 1000);
  const monthDay = `${String(date.getMonth() + 1).padStart(2, "0")}-${String(date.getDate()).padStart(2, "0")}`;
  if (!needsName(entry, scope)) {
    const details = entry.title ? [copy.peerGroup, entry.id, monthDay] : [copy.peerGroup, monthDay];
    return { title: entry.title || String(entry.id), subtitle: details.join(" · ") };
  }
  const id = named ? [entry.id] : [];
  const details = scope === "global" ? [copy.peerUser, ...id, monthDay] : [...id, copy.addedOn(monthDay)];
  return { subtitle: details.join(" · ") };
}

// Telegram rejects a popup whose message is longer than 256 UTF-16 code units.
const maxPopupMessageLength = 256;

export function removalMessage(entry: PeerListEntry, name: string | undefined, removeTitle: (name: string) => string): string {
  const message = removeTitle(entry.title || name || String(entry.id));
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
