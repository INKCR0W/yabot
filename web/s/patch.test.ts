import { expect, it } from "vitest";
import { applySaved, changedValues, initialForm, saveRequest } from "./patch";

it.each([
  ["no edits", { a: true, b: 3 }, { a: true, b: 3 }, {}],
  ["changed keys only", { a: true, b: 3, c: "x" }, { a: false, b: 3, c: "y" }, { a: false, c: "y" }],
  ["invalid numeric drafts", { b: 3 }, { b: "3x" }, { b: "3x" }],
  ["number versus numeric text", { b: 3 }, { b: "3" }, { b: "3" }],
  ["keys missing from the saved values", {}, { a: true }, { a: true }],
])("computes the patch for %s", (_name, saved, edited, expected) => {
  expect(changedValues(saved, edited)).toEqual(expected);
});

it("sends nothing without edits", () => {
  expect(saveRequest(initialForm({ etag: "\"e1\"", values: { a: 1 } }))).toBeUndefined();
});

it("sends the etag returned by the previous save", () => {
  const loaded = initialForm({ etag: "\"e1\"", values: { a: 1, b: true } });
  const first = saveRequest({ ...loaded, edited: { ...loaded.edited, a: 2 } });
  expect(first).toEqual({ ifMatch: "\"e1\"", body: { a: 2 } });

  const afterFirst = applySaved({ etag: "\"e2\"", values: { a: 2, b: true } });
  const second = saveRequest({ ...afterFirst, edited: { ...afterFirst.edited, b: false } });
  expect(second).toEqual({ ifMatch: "\"e2\"", body: { b: false } });
});
