import { describe, expect, it } from "vitest";
import { addablePeerID, filterAdmins, formatPeerRow, needsName, parsePeerRef, peerTitle, removalMessage } from "./peer-list";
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
  peerUser: "User",
};

function entry(id: number): PeerListEntry {
  return { id, added_at: timestamp };
}

describe("formatPeerRow", () => {
  it.each([
    { scope: "group", row: entry(23), named: true, title: undefined, subtitle: "23 · Added 12-02" },
    { scope: "group", row: entry(23), named: false, title: undefined, subtitle: "Added 12-02" },
    { scope: "global", row: entry(23), named: true, title: undefined, subtitle: "User · 23 · 12-02" },
    { scope: "global", row: entry(23), named: false, title: undefined, subtitle: "User · 12-02" },
    { scope: "global", row: { ...entry(-23), title: "Garden" }, named: false, title: "Garden", subtitle: "Group · -23 · 12-02" },
    { scope: "global", row: { ...entry(-23), title: "" }, named: false, title: "-23", subtitle: "Group · 12-02" },
  ] as const)("formats $scope row $row.id named=$named", ({ scope, row, named, title, subtitle }) => {
    expect(formatPeerRow(row, scope, copy, named)).toEqual(title === undefined ? { subtitle } : { title, subtitle });
    expect(needsName(row, scope)).toBe(title === undefined);
  });
});

describe("peerTitle", () => {
  it.each([
    [{ id: 23, name: "Ada", username: "ada" }, "Ada · @ada"],
    [{ id: 23, name: "Ada", username: "" }, "Ada"],
    [{ id: 23, name: "", username: "ada" }, "23"],
  ])("formats %o", (peer, expected) => {
    expect(peerTitle(peer)).toBe(expected);
  });
});

describe("filterAdmins", () => {
  const admins = [{ id: 7120045531, name: "Lin", username: "" }, { id: 7120045537, name: "陈小鱼", username: "Example_Fish" }];
  it.each([
    ["", [7120045531, 7120045537]],
    [" lIN ", [7120045531]],
    ["小鱼", [7120045537]],
    ["example_f", [7120045537]],
    ["@example", [7120045537]],
    ["5537", [7120045537]],
    ["nobody", []],
  ])("finds %j", (query, ids) => {
    expect(filterAdmins(admins, query).map(({ id }) => id)).toEqual(ids);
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

describe("removalMessage", () => {
  const removeTitle = (name: string) => `Remove ${name}?`;
  const entry = (title: string): PeerListEntry => ({ id: -1001, title, added_at: 0 });

  it.each([
    ["a name that fits", "Group", "Remove Group?"],
    ["exactly 256 UTF-16 units", "a".repeat(248), `Remove ${"a".repeat(248)}?`],
    ["one unit over the limit", "a".repeat(249), "Remove -1001?"],
    ["emoji counted as two units each", "\u{1F600}".repeat(128), "Remove -1001?"],
  ])("uses the name or falls back to the ID for %s", (_case, title, expected) => {
    expect(removalMessage(entry(title), undefined, removeTitle)).toBe(expected);
  });

  it("uses the looked-up name of a user", () => {
    expect(removalMessage({ id: 7, added_at: 0 }, "Ada", removeTitle)).toBe("Remove Ada?");
    expect(removalMessage({ id: 7, added_at: 0 }, undefined, removeTitle)).toBe("Remove 7?");
  });
});
