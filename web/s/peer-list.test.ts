import { describe, expect, it } from "vitest";
import { appendPeerPage, formatPeerRow, insertPeerEntry, parsePeerRef } from "./peer-list";
import type { PeerListEntry } from "./peer-list";

describe("parsePeerRef", () => {
  it.each([
    { raw: " 00123 ", group: { kind: "id", value: 123 }, global: { kind: "id", value: 123 } },
    { raw: "-1001234567890", group: undefined, global: { kind: "id", value: -1001234567890 } },
    { raw: " @Public_Group ", group: undefined, global: { kind: "username", value: "@Public_Group" } },
    { raw: "4503599627370495", group: { kind: "id", value: 4503599627370495 }, global: { kind: "id", value: 4503599627370495 } },
    { raw: "4503599627370496", group: undefined, global: undefined },
    { raw: "-4503599627370496", group: undefined, global: undefined },
    { raw: "-0", group: undefined, global: undefined },
    { raw: " ", group: undefined, global: undefined },
    { raw: "1.0", group: undefined, global: undefined },
    { raw: "1e3", group: undefined, global: undefined },
    { raw: "12 34", group: undefined, global: undefined },
    { raw: "@", group: undefined, global: undefined },
    { raw: "@a/b", group: undefined, global: undefined },
  ])("parses $raw for each list", ({ raw, group, global }) => {
    expect(parsePeerRef(raw, "group")).toEqual(group);
    expect(parsePeerRef(raw, "global")).toEqual(global);
  });
});

const timestamp = new Date(2025, 11, 2, 0, 15).getTime() / 1000;
const copy = {
  addedOn: (date: string) => `Added ${date}`,
  peerGroup: "Group",
  peerClearedGroup: "Group (data deleted)",
  peerUser: "User",
};

function entry(id: number, name = "", username = ""): PeerListEntry {
  return { id, name, username, added_at: timestamp };
}

describe("formatPeerRow", () => {
  it.each([
    { scope: "group", row: entry(23, "Ada", "ada"), title: "Ada · @ada", subtitle: "23 · Added 12-02" },
    { scope: "group", row: entry(23, "Ada"), title: "Ada", subtitle: "23 · Added 12-02" },
    { scope: "group", row: entry(23), title: "23", subtitle: "Added 12-02" },
    { scope: "group", row: entry(23, "", "ada"), title: "23", subtitle: "Added 12-02" },
    { scope: "global", row: entry(23, "Ada", "ada"), title: "Ada · @ada", subtitle: "User · 23 · 12-02" },
    { scope: "global", row: entry(23), title: "23", subtitle: "User · 12-02" },
    { scope: "global", row: { ...entry(-23), title: "Garden" }, title: "Garden", subtitle: "Group · -23 · 12-02" },
    { scope: "global", row: { ...entry(-23), title: "" }, title: "-23", subtitle: "Group (data deleted) · 12-02" },
  ] as const)("formats $scope row $title", ({ scope, row, title, subtitle }) => {
    expect(formatPeerRow(row, scope, copy)).toEqual({ title, subtitle });
  });
});

describe("insertPeerEntry", () => {
  it.each([
    { ids: [10, 30], next: 30, added: 20, expected: [10, 20, 30] },
    { ids: [10, 30], next: 30, added: 40, expected: [40, 10, 30] },
    { ids: [40, 10, 30], next: 30, added: 20, expected: [40, 10, 20, 30] },
    { ids: [40, 10], next: 30, added: 30, expected: [40, 10, 30] },
    { ids: [10, 30], next: null, added: 40, expected: [10, 30, 40] },
    { ids: [], next: null, added: 10, expected: [10] },
    { ids: [-30, -10, 10], next: 10, added: -20, expected: [-30, -20, -10, 10] },
  ])("inserts $added into list $ids (cursor $next)", ({ ids, next, added, expected }) => {
    const updated = insertPeerEntry({ entries: ids.map(id => entry(id)), next }, entry(added));
    expect(updated.entries.map(item => item.id)).toEqual(expected);
    expect(updated.next).toBe(next);
  });

  it("keeps the recorded details when an existing entry is added again", () => {
    const existing = entry(10, "Ada");
    const page = { entries: [existing], next: null };
    expect(insertPeerEntry(page, { ...entry(10), added_at: timestamp + 20 }).entries).toEqual([existing]);
  });
});

describe("appendPeerPage", () => {
  it.each([
    { ids: [1, 5, 10] },
    { ids: [-30, -10, 10] },
  ])("keeps a new entry pinned across pages starting with $ids", ({ ids }) => {
    const loaded = { entries: ids.map(id => entry(id)), next: 10 };
    const added = insertPeerEntry(loaded, entry(500));
    expect(added.entries.map(item => item.id)).toEqual([500, ...ids]);

    const extended = appendPeerPage(added, { entries: [entry(20), entry(30)], next: 30 });
    expect(extended.entries.map(item => item.id)).toEqual([500, ...ids, 20, 30]);
    expect(extended.next).toBe(30);

    const complete = appendPeerPage(extended, { entries: [entry(40), entry(500), entry(600)], next: null });
    expect(complete.entries.map(item => item.id)).toEqual([...ids, 20, 30, 40, 500, 600]);
    expect(complete.next).toBeNull();
  });

  it("deduplicates a newly loaded page and adopts its authoritative details", () => {
    const previous = { entries: [entry(60), entry(40), entry(10)], next: 10 };
    const page = { entries: [entry(30), entry(40, "Ada")], next: 40 };
    expect(appendPeerPage(previous, page)).toEqual({
      entries: [entry(60), entry(10), entry(30), entry(40, "Ada")],
      next: 40,
    });
  });
});
