import { expect, it } from "vitest";
import { copies } from "./copy";
import { start } from "./machine";
import { formatRemaining, resultText } from "./view";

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

it.each([
  ["zh", /名字或简介像广告.*1 分钟/],
  ["en", /name or bio looks like an ad.*1 minute /],
] as const)("tells only an applicant declined for their name or bio how to get in, in %s", (lang, help) => {
  const copy = copies[lang];
  const text = (isAdProfile?: boolean) => resultText({ ...start(0)[0], screen: "result", result: "declined", isAdProfile }, copy);
  expect(text(true)).toEqual([copy.results.declined[0], expect.stringMatching(help)]);
  expect(text()).toEqual(copy.results.declined);
});
