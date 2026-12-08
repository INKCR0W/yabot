import { describe, expect, it } from "vitest";
import {
  applicationRow, dayLabel, groupByDay, historyDays, mergePage, moreApplications, reasonText, statusLabel,
} from "./applications";
import type { Application, ApplicationPage } from "./applications";
import type { RenderedSpec } from "./schema/types";

const now = new Date(2026, 11, 8, 15, 0);
const at = (day: number, hour: number, minute = 0) => new Date(2026, 11, day, hour, minute).getTime();

function entry(id: number, requestedAt: number, status = "approved", reason = ""): Application {
  return { id, name: "", username: "", status, reason, requested_at: requestedAt };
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
      "verifier_error", "client_failed", "timeout", "cooldown", "chat_closed", "bot_lost_rights", "error",
    ];
    for (const lang of ["zh", "en"] as const) {
      for (const reason of reasons) {
        expect(reasonText({ status: "declined", reason }, lang), `${lang} ${reason}`).toMatch(/\S/);
      }
    }
    expect(reasonText({ status: "declined", reason: "blacklisted" }, "zh")).toBe("黑名单");
    expect(reasonText({ status: "failed", reason: "bot_lost_rights" }, "en")).toBe("Bot lost permissions");
  });

  it("hides unknown reasons and explains missed and superseded requests without one", () => {
    expect(reasonText({ status: "declined", reason: "something_new" }, "zh")).toBeUndefined();
    expect(reasonText({ status: "declined", reason: "toString" }, "zh")).toBeUndefined();
    expect(reasonText({ status: "approved", reason: "" }, "zh")).toBeUndefined();
    expect(reasonText({ status: "missed", reason: "" }, "zh")).toBe("来不及处理");
    expect(reasonText({ status: "superseded", reason: "" }, "zh")).toBe("又申请了一次");
    expect(reasonText({ status: "missed", reason: "raid" }, "zh")).toBe("申请激增");
  });

  it("formats the row with the name, the time and the reason", () => {
    expect(applicationRow({ ...entry(7, at(8, 9, 5), "declined", "timeout"), name: "王五", username: "wangwu" }, "zh"))
      .toEqual({ title: "王五 · @wangwu", subtitle: "09:05 · 超时未完成" });
    expect(applicationRow(entry(7782323845, at(8, 14, 32), "verifying"), "en"))
      .toEqual({ title: "7782323845", subtitle: "14:32" });
    expect(applicationRow(entry(8, at(8, 14, 32), "declined", "unknown"), "en").subtitle).toBe("14:32");
  });

  it("marks private chat entries after the time", () => {
    const privateEntry: Application = { ...entry(9, at(8, 9, 5), "approved", "verified"), mode: "private" };
    expect(applicationRow(privateEntry, "zh").subtitle).toBe("09:05 · 私信验证 · 验证通过");
    expect(applicationRow(privateEntry, "en").subtitle).toBe("09:05 · Private chat · Verified");
    expect(applicationRow({ ...entry(9, at(8, 9, 5), "verifying"), mode: "private" }, "en").subtitle)
      .toBe("09:05 · Private chat");
    expect(applicationRow({ ...entry(9, at(8, 9, 5), "approved", "verified"), mode: "query" }, "en").subtitle)
      .toBe("09:05 · Verified");
  });
});

describe("pages", () => {
  const first: ApplicationPage = { entries: [entry(1, at(8, 10)), entry(2, at(7, 10))], next: "1765000000000.12", retention_days: 30 };
  const second: ApplicationPage = { entries: [entry(3, at(6, 10))], next: "", retention_days: 14 };

  it("appends a later page and takes its cursor and retention", () => {
    expect(mergePage(first, second, first.next)).toEqual({
      entries: [...first.entries, ...second.entries],
      next: "",
      retention_days: 14,
    });
  });

  it("replaces everything with a first page", () => {
    expect(mergePage(first, second, null)).toBe(second);
    expect(mergePage(undefined, first, null)).toBe(first);
  });

  it("offers the next page, retries a failed one, and hides the cell at the end", () => {
    expect(moreApplications(first.next, undefined)).toBe(first.next);
    expect(moreApplications("", undefined)).toBeUndefined();
    expect(moreApplications("", { message: "busy", before: "1765000000000.12" })).toBe("1765000000000.12");
    expect(moreApplications("x", { message: "busy", before: null })).toBeNull();
  });
});

describe("retention from the settings", () => {
  const guard = (values: Record<string, unknown>): RenderedSpec =>
    ({ feature: "guard", title: "", groups: [], fields: [], values, etag: "" });

  it.each([
    ["an enum string", { history_days: "7" }, 7],
    ["a missing value", {}, undefined],
    ["zero", { history_days: "0" }, undefined],
    ["text", { history_days: "week" }, undefined],
  ])("reads %s", (_name, values, days) => {
    expect(historyDays({ schema_version: 1, specs: [guard(values)] })).toBe(days);
  });

  it("ignores other features", () => {
    expect(historyDays({ schema_version: 1, specs: [{ ...guard({ history_days: "7" }), feature: "general" }] })).toBeUndefined();
  });
});
