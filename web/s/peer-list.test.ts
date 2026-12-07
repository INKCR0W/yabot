import { describe, expect, it } from "vitest";
import { addablePeerID, formatPeerRow, moreCursor, parsePeerRef, removalMessage } from "./peer-list";
import type { LoadFailure, PeerListEntry } from "./peer-list";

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
    { scope: "global", row: { ...entry(-23), title: "" }, title: "-23", subtitle: "Group · 12-02" },
  ] as const)("formats $scope row $title", ({ scope, row, title, subtitle }) => {
    expect(formatPeerRow(row, scope, copy)).toEqual({ title, subtitle });
  });
});

describe("addablePeerID", () => {
  const ready = { kind: "ready", peer: { id: -1001234567893, name: "Promo", username: "promo_group" } } as const;
  it.each([
    { raw: "123", preview: undefined, expected: undefined },
    { raw: "123", preview: ready, expected: 123 },
    { raw: "123", preview: { kind: "missing" }, expected: 123 },
    { raw: "123", preview: { kind: "error", message: "busy" }, expected: 123 },
    { raw: "@promo_group", preview: undefined, expected: undefined },
    { raw: "@promo_group", preview: ready, expected: -1001234567893 },
    { raw: "@promo_group", preview: { kind: "error", message: "busy" }, expected: undefined },
    { raw: "12a", preview: { kind: "missing" }, expected: undefined },
  ] as const)("returns $expected for $raw with preview $preview.kind", ({ raw, preview, expected }) => {
    expect(addablePeerID(parsePeerRef(raw, "global"), preview)).toBe(expected);
  });
});

describe("moreCursor", () => {
  it.each([
    ["offers the next page", 7, undefined, 7],
    ["hides the cell on the last page", null, undefined, undefined],
    ["retries a failed first page even on the last page", null, { message: "busy", after: null }, null],
    ["retries a failed first page instead of the stale next page", 7, { message: "busy", after: null }, null],
    ["retries a failed later page with its own cursor", 9, { message: "busy", after: 7 }, 7],
  ] satisfies [string, number | null, LoadFailure | undefined, number | null | undefined][])(
    "%s",
    (_name, next, failure, expected) => {
      expect(moreCursor(next, failure)).toBe(expected);
    },
  );
});

describe("removalMessage", () => {
  const removeTitle = (name: string) => `Remove ${name}?`;
  const entry = (title: string): PeerListEntry => ({ id: -1001, name: "", username: "", title, added_at: 0 });

  it.each([
    ["a name that fits", "Group", "Remove Group?"],
    ["exactly 256 UTF-16 units", "a".repeat(248), `Remove ${"a".repeat(248)}?`],
    ["one unit over the limit", "a".repeat(249), "Remove -1001?"],
    ["emoji counted as two units each", "\u{1F600}".repeat(128), "Remove -1001?"],
  ])("uses the name or falls back to the ID for %s", (_case, title, expected) => {
    expect(removalMessage(entry(title), removeTitle)).toBe(expected);
  });
});
