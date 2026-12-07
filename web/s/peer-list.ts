export type PeerListScope = "group" | "global";

export type Peer = { id: number; name: string; username: string };

export type PeerListEntry = Peer & { title?: string; added_at: number };

export type PeerListPage = { entries: PeerListEntry[]; next: number | null };

type PeerRef = { kind: "id"; value: number } | { kind: "username"; value: string };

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
  peerClearedGroup: string;
  peerUser: string;
};

export function formatPeerRow(entry: PeerListEntry, scope: PeerListScope, copy: RowCopy): { title: string; subtitle: string } {
  const date = new Date(entry.added_at * 1000);
  const monthDay = `${String(date.getMonth() + 1).padStart(2, "0")}-${String(date.getDate()).padStart(2, "0")}`;
  if (scope === "global" && entry.id < 0) {
    return {
      title: entry.title || String(entry.id),
      subtitle: entry.title
        ? `${copy.peerGroup} · ${entry.id} · ${monthDay}`
        : `${copy.peerClearedGroup} · ${monthDay}`,
    };
  }
  const details = scope === "global" ? [copy.peerUser] : [];
  if (entry.name) {
    details.push(String(entry.id));
  }
  details.push(scope === "global" ? monthDay : copy.addedOn(monthDay));
  return { title: peerTitle(entry), subtitle: details.join(" · ") };
}

export function insertPeerEntry(page: PeerListPage, entry: PeerListEntry): PeerListPage {
  if (page.entries.some(({ id }) => id === entry.id)) {
    return page;
  }
  const { entries, next } = page;
  if (next !== null && entry.id > next) {
    return { entries: [entry, ...entries], next };
  }
  const index = entries.findIndex(({ id }) => id > entry.id && (next === null || id <= next));
  if (index === -1) {
    return { entries: [...entries, entry], next };
  }
  return { entries: [...entries.slice(0, index), entry, ...entries.slice(index)], next };
}

export function appendPeerPage(current: PeerListPage, page: PeerListPage): PeerListPage {
  const byID = new Map([...current.entries, ...page.entries].map(entry => [entry.id, entry]));
  const pinned: PeerListEntry[] = [];
  const sorted: PeerListEntry[] = [];
  for (const entry of byID.values()) {
    if (page.next !== null && entry.id > page.next) {
      pinned.push(entry);
    } else {
      sorted.push(entry);
    }
  }
  sorted.sort((a, b) => a.id - b.id);
  return { entries: [...pinned, ...sorted], next: page.next };
}
