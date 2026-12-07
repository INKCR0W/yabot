import { expect, it } from "vitest";
import { groupFields } from "./groups";

const groups = [
  { id: "basic", title: "Basic" },
  { id: "advanced", title: "Advanced" },
  { id: "empty", title: "Empty" },
];

function fields(entries: [string, string][]) {
  return entries.map(([key, group]) => ({ key, group, label: key, type: "bool", default: false }));
}

it.each([
  {
    name: "group order, field order and a final untitled group",
    entries: [["one", "advanced"], ["two", ""], ["three", "basic"], ["four", "advanced"], ["five", "missing"]],
    expected: [["Basic", ["three"]], ["Advanced", ["one", "four"]], [undefined, ["two", "five"]]],
  },
  { name: "only ungrouped fields", entries: [["one", "missing"]], expected: [[undefined, ["one"]]] },
  { name: "no fields", entries: [], expected: [] },
] satisfies { name: string; entries: [string, string][]; expected: [string | undefined, string[]][] }[])(
  "handles $name",
  ({ entries, expected }) => {
    const grouped = groupFields({ groups, fields: fields(entries) });
    expect(grouped.map(group => [group.title, group.fields.map(field => field.key)])).toEqual(expected);
  },
);
