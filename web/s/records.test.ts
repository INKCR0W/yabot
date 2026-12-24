import { expect, it } from "vitest";
import { dayTimeText } from "./records";

const now = new Date(2026, 11, 8, 15, 0);

it("labels a time with the day and the clock time", () => {
  expect(dayTimeText(new Date(2026, 11, 8, 9, 5).getTime(), now, "zh")).toBe("今天 09:05");
  expect(dayTimeText(new Date(2026, 11, 7, 23, 40).getTime(), now, "en")).toBe("Yesterday 23:40");
  expect(dayTimeText(new Date(2026, 11, 2, 14, 32).getTime(), now, "zh")).toBe("12月2日 14:32");
});
