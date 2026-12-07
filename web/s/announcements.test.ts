import { expect, it } from "vitest";
import { canSendAnnouncement, shouldPollAnnouncement } from "./announcements";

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

it.each([
  [true, true, true],
  [true, false, false],
  [false, true, false],
  [false, false, false],
])("polls when running is %s and the page is on top %s", (running, onTop, expected) => {
  expect(shouldPollAnnouncement(running, onTop)).toBe(expected);
});
