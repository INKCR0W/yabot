import { expect, it } from "vitest";
import { canSendAnnouncement } from "./announcements";

it.each([
  { name: "empty", text: "", running: false, expected: false },
  { name: "one character", text: "字", running: false, expected: true },
  { name: "one space", text: " ", running: false, expected: true },
  { name: "at the limit", text: "a".repeat(4096), running: false, expected: true },
  { name: "a surrogate pair at the limit", text: "a".repeat(4094) + "📣", running: false, expected: true },
  { name: "a surrogate pair over the limit", text: "a".repeat(4095) + "📣", running: false, expected: false },
  { name: "a send is running", text: "Hello", running: true, expected: false },
])("can send an announcement with $name", ({ text, running, expected }) => {
  expect(canSendAnnouncement(text, running)).toBe(expected);
});
