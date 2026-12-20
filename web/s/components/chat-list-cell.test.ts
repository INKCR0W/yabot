import type { VNode } from "preact";
import { expect, it } from "vitest";
import { settingsText } from "../text";
import { ChatListCell } from "./chat-list-cell";

it.each([
  ["supergroup", "chatUnassigned"],
  ["channel", "chatWorking"],
] as const)("shows the status of an active %s without an assigned bot", (type, key) => {
  const chat = { id: 1, title: "Chat", type, state: "active" as const, guard_assigned: false };
  const cell = ChatListCell({ chat, onClick: () => {} }) as VNode<{ subtitle: VNode }>;
  expect(JSON.stringify(cell.props.subtitle)).toContain(settingsText()[key]);
});
