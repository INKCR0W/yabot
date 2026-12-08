import { expect, it } from "vitest";
import { combineChat } from "./chat";

const detail = { id: 1, title: "Group", state: "active" as const, guard_assigned: true, summaries: [] };
const settings = { schema_version: 1, specs: [] };
const forbidden = { ok: false, status: 403, code: "forbidden", message: "Access denied." } as const;
const notAdmin = { ok: false, status: 403, code: "bot_not_admin", message: "The bot is not an admin." } as const;
const busy = { ok: false, status: 503, code: "busy", message: "The server is busy. Try again later." } as const;
const network = { ok: false, status: 0, code: "network", message: "Could not connect." } as const;

it("joins the detail and the settings", () => {
  expect(combineChat({ ok: true, status: 200, data: detail }, { ok: true, status: 200, data: settings }))
    .toEqual({ ok: true, status: 200, data: { detail, settings } });
});

it.each([
  ["busy detail", busy, forbidden],
  ["detail on no network", network, forbidden],
  ["busy settings", forbidden, busy],
] as const)("reports lost access over %s", (_name, detailResult, settingsResult) => {
  expect(combineChat(detailResult, settingsResult)).toBe(forbidden);
});

it.each([
  ["busy detail", busy, notAdmin],
  ["busy settings", notAdmin, busy],
] as const)("reports any 403 over %s", (_name, detailResult, settingsResult) => {
  expect(combineChat(detailResult, settingsResult)).toBe(notAdmin);
});

it("reports lost access over another 403", () => {
  expect(combineChat(notAdmin, forbidden)).toBe(forbidden);
});

it("reports the detail failure first when neither is forbidden", () => {
  expect(combineChat(busy, network)).toBe(busy);
  expect(combineChat({ ok: true, status: 200, data: detail }, network)).toBe(network);
});
