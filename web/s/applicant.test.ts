import { describe, expect, it } from "vitest";
import {
  avatarLetter, avatarURL, birthdateText, blacklistAction, currentApplication, dcText, fullName, languageText, memberStatusText,
  ratingText, requestedText,
} from "./applicant";
import type { Application } from "./applications";

const now = new Date(2026, 11, 8, 15, 0);

describe("head", () => {
  it("joins the first and last name", () => {
    expect(fullName({ first_name: "Ann", last_name: "Lee" })).toBe("Ann Lee");
    expect(fullName({ first_name: "张三" })).toBe("张三");
    expect(fullName({})).toBe("");
  });

  it("uses the first character of the name as the letter avatar", () => {
    expect(avatarLetter("ann")).toBe("A");
    expect(avatarLetter("  张三")).toBe("张");
    expect(avatarLetter("😀 Smile")).toBe("😀");
    expect(avatarLetter("")).toBe("#");
    expect(avatarLetter("   ")).toBe("#");
  });

  it("builds the public userpic URL from the username", () => {
    expect(avatarURL("zhangsan")).toBe("https://t.me/i/userpic/320/zhangsan.jpg");
  });
});

describe("member status", () => {
  it.each([
    ["creator", "群主", "Owner", false],
    ["administrator", "管理员", "Admin", false],
    ["member", "成员", "Member", false],
    ["restricted", "受限", "Restricted", false],
    ["left", "不在群里", "Not in the group", true],
  ] as const)("labels %s", (status, zh, en, danger) => {
    expect(memberStatusText({ status }, now, "zh")).toEqual({ text: zh, danger });
    expect(memberStatusText({ status }, now, "en")).toEqual({ text: en, danger });
  });

  it("adds the admin title", () => {
    expect(memberStatusText({ status: "administrator", title: "审核" }, now, "zh")?.text).toBe("管理员（审核）");
    expect(memberStatusText({ status: "administrator", title: "Mod" }, now, "en")?.text).toBe("Admin (Mod)");
  });

  it("says a ban without an end is permanent", () => {
    expect(memberStatusText({ status: "kicked" }, now, "zh")).toEqual({ text: "已封禁，永久", danger: true });
    expect(memberStatusText({ status: "kicked" }, now, "en")?.text).toBe("Banned, permanently");
  });

  it("shows when a ban or restriction ends, with the year only when it is another year", () => {
    const thisYear = new Date(2026, 11, 28, 9, 0).getTime();
    const nextYear = new Date(2027, 0, 3, 9, 0).getTime();
    expect(memberStatusText({ status: "kicked", until: thisYear }, now, "zh")?.text).toBe("已封禁，到 12月28日");
    expect(memberStatusText({ status: "kicked", until: thisYear }, now, "en")?.text).toBe("Banned until Dec 28");
    expect(memberStatusText({ status: "restricted", until: nextYear }, now, "zh")?.text).toBe("受限，到 2027年1月3日");
    expect(memberStatusText({ status: "restricted", until: nextYear }, now, "en")?.text).toBe("Restricted until Jan 3, 2027");
  });

  it("has nothing to show for a missing or unknown status", () => {
    expect(memberStatusText({}, now, "zh")).toBeUndefined();
    expect(memberStatusText({ status: "banned" as never }, now, "en")).toBeUndefined();
  });
});

describe("profile values", () => {
  it("formats a birthday with or without the year", () => {
    expect(birthdateText({ day: 14, month: 3, year: 1996 }, "zh")).toBe("1996年3月14日");
    expect(birthdateText({ day: 14, month: 3 }, "zh")).toBe("3月14日");
    expect(birthdateText({ day: 14, month: 3, year: 1996 }, "en")).toBe("Mar 14, 1996");
    expect(birthdateText({ day: 29, month: 2 }, "en")).toBe("Feb 29");
  });

  it("names the inferred region of a data center", () => {
    expect(dcText(4, "zh")).toBe("DC4 · 欧洲（推断）");
    expect(dcText(1, "en")).toBe("DC1 · Americas (inferred)");
    expect(dcText(5, "en")).toBe("DC5 · Asia (inferred)");
    expect(dcText(9, "zh")).toBe("DC9（推断）");
    expect(dcText(9, "en")).toBe("DC9 (inferred)");
  });

  it("shows the rating as a level", () => {
    expect(ratingText(3, "zh")).toBe("3 级");
    expect(ratingText(3, "en")).toBe("Level 3");
    expect(ratingText(-2, "zh")).toBe("-2 级");
  });

  it("names the client language in the UI language and keeps the tag", () => {
    expect(languageText("zh-hans", "zh")).toBe("简体中文 · zh-hans");
    expect(languageText("en", "zh")).toBe("英语 · en");
    expect(languageText("uk", "en")).toBe("Ukrainian · uk");
  });

  it("shows just the tag when the language has no name or the tag is invalid", () => {
    expect(languageText("xx-yy", "en")).toBe("xx-yy");
    expect(languageText("not a tag", "zh")).toBe("not a tag");
  });

  it("labels the request time with the day and the clock time", () => {
    expect(requestedText(new Date(2026, 11, 8, 9, 5).getTime(), now, "zh")).toBe("今天 09:05");
    expect(requestedText(new Date(2026, 11, 7, 23, 40).getTime(), now, "en")).toBe("Yesterday 23:40");
    expect(requestedText(new Date(2026, 11, 2, 14, 32).getTime(), now, "zh")).toBe("12月2日 14:32");
  });
});

describe("current application", () => {
  const record = (status: string, requested_at: number): Application => ({ id: 5, status, reason: "", requested_at });

  it("prefers the record with the same time and status", () => {
    const history = [record("superseded", 2000), record("approved", 2000), record("declined", 1000)];
    expect(currentApplication(record("approved", 2000), history)).toBe(1);
  });

  it("follows a request that closed after the list loaded", () => {
    const history = [record("approved", 2000), record("declined", 1000)];
    expect(currentApplication(record("verifying", 2000), history)).toBe(0);
  });

  it("marks nothing when the time is ambiguous or missing", () => {
    const history = [record("approved", 2000), record("superseded", 2000)];
    expect(currentApplication(record("verifying", 2000), history)).toBe(-1);
    expect(currentApplication(record("verifying", 3000), history)).toBe(-1);
  });
});

it.each([
  [{ blacklisted: false, profile: null }, "ban"],
  [{ blacklisted: false, profile: { status: "member" } }, "ban"],
  [{ blacklisted: false, profile: { status: "kicked" } }, "ban"],
  [{ blacklisted: false, profile: { status: "administrator" } }, undefined],
  [{ blacklisted: false, profile: { status: "creator" } }, undefined],
  [{ blacklisted: true, profile: { status: "administrator" } }, "remove"],
  [{ blacklisted: true, profile: null }, "remove"],
] as const)("offers the blacklist action for %j", (detail, expected) => {
  expect(blacklistAction(detail)).toBe(expected);
});
