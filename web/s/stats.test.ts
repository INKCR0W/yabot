import { expect, it } from "vitest";
import { barPercent, formatCount, summarize, weekday } from "./stats";

it.each([
  [0, "0"],
  [999, "999"],
  [1000, "1,000"],
  [1234567, "1,234,567"],
] as const)("groups digits in %i", (count, expected) => {
  expect(formatCount(count)).toBe(expected);
});

it.each([
  ["2026-12-09", 3],
  ["2026-12-13", 0],
  ["2024-02-29", 4],
  ["2027-01-01", 5],
] as const)("uses the calendar weekday of %s", (date, expected) => {
  expect(weekday(date)).toBe(expected);
});

it.each([
  {
    name: "no activity",
    counts: [[0, 0, 0], [0, 0, 0], [0, 0, 0], [0, 0, 0], [0, 0, 0], [0, 0, 0], [0, 0, 0]],
    expected: { approved: 0, declined: 0, queued: 0, peak: 0 },
  },
  {
    name: "an earlier peak and a quiet day",
    counts: [[7, 38, 0], [1, 52, 1], [0, 0, 0], [60, 27, 4], [8, 6, 0], [2, 11, 0], [3, 12, 2]],
    expected: { approved: 81, declined: 146, queued: 7, peak: 52 },
  },
] as const)("sums all seven days with $name", ({ counts, expected }) => {
  const days = counts.map(([approved, declined, queued], i) => ({
    date: `2026-12-${10 + i}`, approved, declined, queued,
  }));
  expect(summarize(days)).toEqual(expected);
});

it.each([
  [0, 0, 0],
  [0, 12, 0],
  [1, 12844, 4],
  [3, 12, 25],
  [12, 12, 100],
])("scales %i blocks against a peak of %i", (count, peak, expected) => {
  expect(barPercent(count, peak)).toBe(expected);
});
