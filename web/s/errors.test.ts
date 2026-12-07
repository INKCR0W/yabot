import { expect, it } from "vitest";
import { errorKind } from "./errors";
import type { ErrorKind } from "./errors";

const field = { code: "invalid_value", message: "Enter a valid value." };

it.each([
  ["unauthorized", { status: 401, code: "unauthorized" }, "unauthorized"],
  ["forbidden", { status: 403, code: "forbidden" }, "forbidden"],
  ["bot not admin", { status: 403, code: "bot_not_admin" }, "message"],
  ["invalid with fields", { status: 422, code: "invalid", fields: { max_attempts: field } }, "invalid"],
  ["invalid without fields", { status: 422, code: "invalid", fields: {} }, "message"],
  ["unavailable channel", { status: 422, code: "channel_unavailable" }, "message"],
  ["another 422 code with fields", { status: 422, code: "channel_unavailable", fields: { status_channel: field } }, "message"],
  ["etag conflict", { status: 409, code: "conflict" }, "message"],
  ["busy", { status: 503, code: "busy" }, "message"],
  ["network failure", { status: 0, code: "network" }, "message"],
] satisfies [string, Parameters<typeof errorKind>[0], ErrorKind][])("classifies %s", (_name, result, expected) => {
  expect(errorKind(result)).toBe(expected);
});
