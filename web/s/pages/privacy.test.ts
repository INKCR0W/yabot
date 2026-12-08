import { expect, it } from "vitest";
import { policy } from "./privacy";

it("labels every stored data category in both languages", () => {
  const codes = ["guard_history", "settings_audit", "chats_owner", "chat_lists", "language_preference"];
  for (const text of [policy.zh, policy.en]) {
    expect(Object.keys(text.categories).sort()).toEqual([...codes].sort());
  }
  expect(policy.zh.categories.language_preference).toEqual({
    label: "语言偏好",
    retention: "直到改回跟随 Telegram 或删除我的数据",
  });
});
