import { expect, it } from "vitest";
import { settingsText } from "./text";

it.each([
  ["zh", ["入群验证", "管理命令"],
    "复制“入群验证”和“管理命令”的全部设置，会覆盖对方群现有的设置。管理权限、黑名单和白名单不会复制。"],
  ["zh", ["入群验证", "广告拦截", "管理命令"],
    "复制“入群验证”、“广告拦截”和“管理命令”的全部设置，会覆盖对方群现有的设置。管理权限、黑名单和白名单不会复制。"],
  ["en", ["Join request verification", "Moderation commands"],
    "Copies all Join request verification and Moderation commands settings, replacing the other group's current ones. Access, the blacklist and allowlists are not copied."],
  ["en", ["Join request verification", "Ad blocking", "Moderation commands"],
    "Copies all Join request verification, Ad blocking and Moderation commands settings, replacing the other group's current ones. Access, the blacklist and allowlists are not copied."],
] as const)("names the copied settings in %s: %j", (lang, titles, expected) => {
  expect(settingsText(lang).copyFooter(titles)).toBe(expected);
});
