import { expect, it } from "vitest";
import { assertVerifyBudget } from "./budget.mjs";

it.each([
  { sizes: [6000, 6287], total: 12287 },
  { sizes: [6000, 6288], total: 12288 },
])("accepts $total bytes of Brotli JS", ({ sizes, total }) => {
  expect(assertVerifyBudget(sizes)).toBe(total);
});

it("rejects a combined size one byte beyond the budget", () => {
  expect(() => assertVerifyBudget([6000, 6289])).toThrow("12289 bytes Brotli");
});
