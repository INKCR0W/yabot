import { expect, it } from "vitest";
import { parseField } from "./types";
import type { RawField } from "./types";

const base = { key: "example", label: "Example", group: "general" };

it.each([
  [{ type: "bool", default: false }, { type: "bool", default: false }],
  [{ type: "int", default: 3, min: 1, max: 5, step: 2 }, { type: "int", default: 3, min: 1, max: 5, step: 2 }],
  [{ type: "duration", default: 90, min: 0, max: 120 }, { type: "duration", default: 90, min: 0, max: 120 }],
  [
    { type: "enum", default: "queue", options: [{ value: "queue", label: "Manual review" }] },
    { type: "enum", default: "queue", options: [{ value: "queue", label: "Manual review" }] },
  ],
  [{ type: "text", default: "example" }, { type: "unknown", originalType: "text" }],
] satisfies [Pick<RawField, "type" | "default" | "min" | "max" | "step" | "options">, object][])(
  "parses the field represented by %j",
  (raw, expected) => {
    expect(parseField({ ...base, ...raw })).toEqual({ ...base, ...expected });
  },
);

it.each(["int", "duration"])("accepts omitted optional properties for %s", type => {
  expect(parseField({ ...base, type, default: 0 })).toEqual({ ...base, type, default: 0 });
});
