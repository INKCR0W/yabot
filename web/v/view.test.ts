import { expect, it } from "vitest";
import { copies } from "./copy";
import { start } from "./machine";
import { formatRemaining } from "./view";

const site = { site_key: "key", action: "guard", cdata: "abc" };

it.each([
  ["zh", "入群验证", "加入「Go」"],
  ["en", "Verify to join", "Join “Go”"],
] as const)("shows a generic %s heading when the group title is empty", (lang, generic, named) => {
  expect(copies[lang].join("")).toBe(generic);
  expect(copies[lang].join("Go")).toBe(named);
});

it.each([
  [60_000, "1:00"],
  [59_001, "1:00"],
  [59_000, "0:59"],
  [500, "0:01"],
  [0, "0:00"],
  [-1_000, "0:00"],
])("shows %i ms left as %s, rounding partial seconds up", (leftMs, expected) => {
  const [state] = start(10_000);
  const session = { title: "Group", attempt: 1, maxAttempts: 3, deadlineMs: 10_000 + leftMs, site };
  expect(formatRemaining({ ...state, session })).toBe(expected);
});
