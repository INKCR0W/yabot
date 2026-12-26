import { expect, it } from "vitest";
import { adActionText, adBadge, adContentText, adKindText, adsQuery, adSourceText, adSubtitle, groupAdsByDay } from "./ads";
import type { AdRecord } from "./ads";

const now = new Date(2026, 11, 8, 15, 0);
const at = (day: number, hour: number, minute = 0) => new Date(2026, 11, day, hour, minute).getTime();

function record(changes: Partial<AdRecord> = {}): AdRecord {
  return {
    id: 1, user_id: 7000000001, content: "text", text: "Hello", kind: "ad", source: "model", part: "text", message: "kept", member: "none", dismissed: false,
    sent_at: at(8, 13, 21), ...changes,
  };
}

it.each([
  ["all", "", null, ""],
  ["ad", "", null, "?kind=ad"],
  ["unsure", "mika", "1796631600.88", "?kind=unsure&search=mika&before=1796631600.88"],
] as const)("asks for %s records matching %j before %s", (filter, search, before, expected) => {
  expect(adsQuery(filter, search, before)).toBe(expected);
});

it.each([
  ["a dismissed record, whatever was done", { dismissed: true, member: "banned", message: "deleted", kind: "unsure" }, "不是广告", "Not an ad", "ok"],
  ["a ban before the deletion", { member: "banned", message: "deleted" }, "已封禁", "Banned", "warn"],
  ["a failed ban before the deletion", { member: "failed", message: "deleted" }, "封禁失败", "Couldn't ban", "warn"],
  ["a deletion before the kind", { message: "deleted", kind: "unsure" }, "已删除", "Deleted", "warn"],
  ["a failed deletion", { message: "failed" }, "删除失败", "Couldn't delete", "warn"],
  ["an unsure message left alone", { kind: "unsure" }, "拿不准", "Unsure", "muted"],
  ["an ad left alone", {}, "只记录", "Recorded only", "muted"],
  ["adult content left alone", { kind: "adult" }, "只记录", "Recorded only", "muted"],
] as const)("labels %s", (_name, changes, zh, en, tone) => {
  expect(adBadge(record(changes), "zh")).toEqual({ text: zh, tone });
  expect(adBadge(record(changes), "en")).toEqual({ text: en, tone });
});

it.each([
  [{}, "只记录", "Recorded only"],
  [{ message: "deleted" }, "已删除消息", "Message deleted"],
  [{ message: "deleted", member: "banned" }, "已删除消息并封禁", "Message deleted and sender banned"],
  [{ message: "deleted", member: "failed" }, "已删除消息，封禁失败", "Message deleted, couldn't ban the sender"],
  [{ message: "failed", member: "banned" }, "已封禁，删除消息失败", "Sender banned, couldn't delete the message"],
  [{ message: "failed", member: "failed" }, "删除消息和封禁都失败", "Couldn't delete the message or ban the sender"],
  [{ message: "deleted", member: "banned", dismissed: true }, "已标为“不是广告”", "Marked as not an ad"],
] as const)("tells what was done for %j", (changes, zh, en) => {
  expect(adActionText(record(changes), "zh")).toBe(zh);
  expect(adActionText(record(changes), "en")).toBe(en);
});

it("names the kind and who decided", () => {
  expect((["ad", "adult", "unsure"] as const).map(kind => adKindText(kind, "zh"))).toEqual(["广告", "成人内容", "拿不准"]);
  expect((["ad", "adult", "unsure"] as const).map(kind => adKindText(kind, "en"))).toEqual(["Ad", "Adult content", "Unsure"]);
  expect((["review", "model"] as const).map(source => adSourceText(source, "zh"))).toEqual(["AI 复核", "模型直接判断"]);
  expect((["review", "model"] as const).map(source => adSourceText(source, "en"))).toEqual(["AI review", "Model only"]);
});

it("puts the time before the message", () => {
  expect(adSubtitle(record({ sent_at: at(8, 9, 5), text: "Easy money" }), "zh")).toBe("09:05 · Easy money");
  expect(adSubtitle(record({ sent_at: at(8, 9, 5), text: "😀".repeat(1000) }), "zh")).toBe(`09:05 · ${"😀".repeat(100)}`);
});

it.each([
  ["text", "Easy money", "Easy money", "消息", "Message"],
  ["sticker", "[表情包] Easy money", "[Sticker] Easy money", "表情包名称", "Sticker pack name"],
  ["contact", "[名片] Easy money", "[Contact] Easy money", "名片上的名字", "Contact name"],
] as const)("tells what the text of a %s is", (content, zh, en, zhLabel, enLabel) => {
  const entry = record({ sent_at: at(8, 9, 5), content, text: "Easy money" });
  expect([adSubtitle(entry, "zh"), adSubtitle(entry, "en")]).toEqual([`09:05 · ${zh}`, `09:05 · ${en}`]);
  expect([adContentText(content, "zh"), adContentText(content, "en")]).toEqual([zhLabel, enLabel]);
});

it("groups by the day the message was sent", () => {
  const today = record({ id: 3 });
  const late = record({ id: 2, sent_at: at(7, 23, 59) });
  const early = record({ id: 1, sent_at: at(7, 0, 1) });
  expect(groupAdsByDay([today, late, early], now, "zh")).toEqual([
    { label: "今天", entries: [today] }, { label: "昨天", entries: [late, early] },
  ]);
});
