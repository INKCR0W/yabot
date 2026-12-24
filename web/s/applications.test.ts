import { describe, expect, it } from "vitest";
import { applicationsQuery, applicationSubtitle, groupByDay, modeText, reasonText, statusLabel } from "./applications";
import type { Application, ApplicationPage } from "./applications";
import { appendPage, dayLabel } from "./records";

const now = new Date(2026, 11, 8, 15, 0);
const at = (day: number, hour: number, minute = 0) => new Date(2026, 11, day, hour, minute).getTime();

function entry(id: number, requestedAt: number, status = "approved", reason = ""): Application {
  return { id, status, reason, requested_at: requestedAt };
}

describe("day groups", () => {
  it("labels today, yesterday and older days in both languages", () => {
    expect(dayLabel(at(8, 0, 1), now, "zh")).toBe("今天");
    expect(dayLabel(at(7, 23, 59), now, "zh")).toBe("昨天");
    expect(dayLabel(at(6, 9), now, "zh")).toBe("12月6日");
    expect(dayLabel(at(8, 9), now, "en")).toBe("Today");
    expect(dayLabel(at(7, 9), now, "en")).toBe("Yesterday");
    expect(dayLabel(at(6, 9), now, "en")).toBe("Dec 6");
  });

  it("recognizes yesterday across a month boundary", () => {
    const first = new Date(2026, 11, 1, 8, 0);
    expect(dayLabel(new Date(2026, 10, 30, 22, 0).getTime(), first, "zh")).toBe("昨天");
    expect(dayLabel(new Date(2026, 10, 29, 22, 0).getTime(), first, "zh")).toBe("11月29日");
  });

  it("groups by local day in first-seen order and keeps the order within a day", () => {
    const active = entry(1, at(8, 14, 32), "verifying");
    const later = entry(2, at(8, 14, 40));
    const earlier = entry(3, at(8, 11, 2));
    const yesterday = entry(4, at(7, 23, 17));
    const older = entry(5, at(6, 9, 12));
    const days = groupByDay([active, later, earlier, yesterday, older], now, "zh");
    expect(days).toEqual([
      { label: "今天", entries: [active, later, earlier] },
      { label: "昨天", entries: [yesterday] },
      { label: "12月6日", entries: [older] },
    ]);
  });
});

describe("statuses and reasons", () => {
  it.each([
    ["verifying", "验证中", "live"],
    ["approved", "已通过", "ok"],
    ["declined", "已拒绝", "warn"],
    ["queued", "转交管理员", "muted"],
    ["missed", "未处理", "muted"],
    ["superseded", "已作废", "muted"],
    ["expired", "已过期", "muted"],
    ["withdrawn", "已撤回", "muted"],
    ["failed", "未完成", "muted"],
  ])("labels %s", (status, text, tone) => {
    expect(statusLabel(status, "zh")).toEqual({ text, tone });
    expect(statusLabel(status, "en")?.tone).toBe(tone);
  });

  it("leaves unknown statuses out", () => {
    expect(statusLabel("pending", "zh")).toBeUndefined();
    expect(statusLabel("constructor", "en")).toBeUndefined();
  });

  it("names every reason in both languages", () => {
    const reasons = [
      "verified", "blacklisted", "degraded", "disabled", "raid", "chat_limit", "verify_failed", "attempts_exhausted",
      "verifier_error", "client_failed", "ad_name", "ad_bio", "timeout", "timeout_unopened", "timeout_opened", "cooldown", "admin_handled", "chat_closed", "bot_lost_rights", "error",
    ];
    for (const lang of ["zh", "en"] as const) {
      for (const reason of reasons) {
        expect(reasonText({ status: "declined", reason }, lang), `${lang} ${reason}`).toMatch(/\S/);
      }
    }
    expect(reasonText({ status: "declined", reason: "blacklisted" }, "zh")).toBe("黑名单");
    expect(reasonText({ status: "declined", reason: "ad_name" }, "zh")).toBe("名字像广告");
    expect(reasonText({ status: "queued", reason: "ad_bio" }, "zh")).toBe("简介像广告");
    expect(reasonText({ status: "failed", reason: "bot_lost_rights" }, "en")).toBe("Bot lost permissions");
    expect(reasonText({ status: "declined", reason: "timeout_unopened" }, "zh")).toBe("未打开验证页");
    expect(reasonText({ status: "declined", reason: "timeout_opened" }, "zh")).toBe("打开后超时");
    expect(reasonText({ status: "declined", reason: "timeout_unopened" }, "en")).toBe("Never opened");
    expect(reasonText({ status: "declined", reason: "timeout_opened" }, "en")).toBe("Opened, timed out");
  });

  it.each([
    ["script_timeout", "无法验证：验证组件加载超时", "Couldn't verify: verification timed out while loading"],
    ["widget_timeout", "无法验证：验证组件没有响应", "Couldn't verify: verification didn't respond"],
    ["load_error", "无法验证：验证组件加载失败", "Couldn't verify: verification failed to load"],
    ["unsupported", "无法验证：设备不支持", "Couldn't verify: device not supported"],
    ["not_in_telegram", "无法验证：不是在 Telegram 里打开的", "Couldn't verify: not opened in Telegram"],
    ["300010", "无法验证：Turnstile 错误 300010", "Couldn't verify: Turnstile error 300010"],
    ["other", "无法验证", "Couldn't verify"],
    ["3000101", "无法验证", "Couldn't verify"],
    ["toString", "无法验证", "Couldn't verify"],
    [undefined, "无法验证", "Couldn't verify"],
  ])("explains a client failure with code %s", (code, zh, en) => {
    const failed = { status: "declined", reason: "client_failed", client_error: code };
    expect(reasonText(failed, "zh")).toBe(zh);
    expect(reasonText(failed, "en")).toBe(en);
    expect(reasonText({ ...failed, reason: "timeout" }, "zh")).toBe("超时未完成");
  });

  it("hides unknown reasons and explains missed and superseded requests without one", () => {
    expect(reasonText({ status: "declined", reason: "something_new" }, "zh")).toBeUndefined();
    expect(reasonText({ status: "declined", reason: "toString" }, "zh")).toBeUndefined();
    expect(reasonText({ status: "approved", reason: "" }, "zh")).toBeUndefined();
    expect(reasonText({ status: "missed", reason: "" }, "zh")).toBe("来不及处理");
    expect(reasonText({ status: "superseded", reason: "" }, "zh")).toBe("又申请了一次");
    expect(reasonText({ status: "missed", reason: "raid" }, "zh")).toBe("申请激增");
  });

  it("formats the subtitle with the time and the reason", () => {
    expect(applicationSubtitle(entry(7, at(8, 9, 5), "declined", "timeout"), "zh")).toBe("09:05 · 超时未完成");
    expect(applicationSubtitle(entry(7782323845, at(8, 14, 32), "verifying"), "en")).toBe("14:32");
    expect(applicationSubtitle(entry(8, at(8, 14, 32), "declined", "unknown"), "en")).toBe("14:32");
  });

  it("marks private chat entries after the time", () => {
    const privateEntry: Application = { ...entry(9, at(8, 9, 5), "approved", "verified"), mode: "private" };
    expect(applicationSubtitle(privateEntry, "zh")).toBe("09:05 · 私信验证 · 验证通过");
    expect(applicationSubtitle(privateEntry, "en")).toBe("09:05 · Private chat · Verified");
    expect(applicationSubtitle({ ...entry(9, at(8, 9, 5), "verifying"), mode: "private" }, "en"))
      .toBe("09:05 · Private chat");
    expect(applicationSubtitle({ ...entry(9, at(8, 9, 5), "approved", "verified"), mode: "query" }, "en"))
      .toBe("09:05 · Verified");
  });

  it("names where the applicant was verified, the join request page when the mode is missing", () => {
    expect(modeText("private", "zh")).toBe("私信验证");
    expect(modeText("query", "zh")).toBe("申请页");
    expect(modeText(undefined, "en")).toBe("Join request page");
  });
});

describe("pages", () => {
  const first: ApplicationPage = { entries: [entry(1, at(8, 10)), entry(2, at(7, 10))], next: "1765000000000.12", retention_days: 30 };
  const second: ApplicationPage = { entries: [entry(3, at(6, 10))], next: "", retention_days: 14 };

  it("appends a later page and takes its cursor and retention", () => {
    expect(appendPage(first, second)).toEqual({
      entries: [...first.entries, ...second.entries],
      next: "",
      retention_days: 14,
    });
  });
});

it.each([
  ["all", "", null, ""],
  ["all", "", "1796631600000.88", "?before=1796631600000.88"],
  ["declined", "", null, "?status=declined"],
  ["all", "@小 满&", null, "?search=%40%E5%B0%8F+%E6%BB%A1%26"],
  ["other", "mika", "1796631600000.88", "?status=other&search=mika&before=1796631600000.88"],
] as const)("asks for %s records matching %j before %s", (filter, search, before, expected) => {
  expect(applicationsQuery(filter, search, before)).toBe(expected);
});
