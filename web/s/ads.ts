import type { Language } from "../shared/lang";
import type { UserProfile } from "./applicant";
import { clockText, groupRecordsByDay, recordsQuery } from "./records";
import type { Badge, RecordDay } from "./records";

export type AdPart = "text" | "name" | "bio" | "channel";

export type AdContent = "text" | "sticker" | "contact";

export type AdRecord = {
  id: number;
  user_id: number;
  // The sender's name and username at the time of the message; missing when they had none.
  name?: string;
  username?: string;
  // What the text is: the message, the name of a sticker pack, or the name of a shared contact.
  content: AdContent;
  text: string;
  kind: "ad" | "adult" | "unsure";
  // Whether the model decided alone or an AI service reviewed the message.
  source: "model" | "review";
  // What the result is about: the message, or the sender's name, bio or channel.
  part: AdPart;
  message: "kept" | "deleted" | "failed";
  member: "none" | "banned" | "failed";
  // Marked as not an ad by an admin.
  dismissed: boolean;
  // Unix milliseconds.
  sent_at: number;
};

export type AdDetail = {
  record: AdRecord;
  // The last person who chose an action, if anyone did; without a name if Telegram did not tell it.
  handler: { id: number; name?: string } | null;
  // Further records of the same sender, the newest first.
  others: readonly AdRecord[];
  profile: UserProfile | null;
  blacklisted: boolean;
};

export type AdFilter = "all" | AdRecord["kind"];

export const adFilters: readonly AdFilter[] = ["all", "ad", "unsure", "adult"];

export function adsQuery(filter: AdFilter, search: string, before: string | null): string {
  return recordsQuery("kind", filter, search, before);
}

export function groupAdsByDay(records: readonly AdRecord[], now: Date, lang: Language): RecordDay<AdRecord>[] {
  return groupRecordsByDay(records, record => record.sent_at, now, lang);
}

export type AdAction = "ban" | "delete" | "dismiss";

// Telegram lets bots delete messages for 48 hours.
const deletableMs = 48 * 60 * 60 * 1000;

// What can still be done about a record; banning also deletes the message if it can still be deleted. The blacklist
// decides about the ban, because the sender may have been banned or unbanned elsewhere.
export function adActions({ record, blacklisted }: Pick<AdDetail, "record" | "blacklisted">, now: Date): AdAction[] {
  const { message, member, dismissed, sent_at: sentAt } = record;
  const actions: AdAction[] = [];
  if (!blacklisted || member === "failed") {
    actions.push("ban");
  }
  if (message !== "deleted" && now.getTime() - sentAt < deletableMs) {
    actions.push("delete");
  }
  if (!dismissed) {
    actions.push("dismiss");
  }
  return actions;
}

const copy = {
  zh: {
    kinds: { ad: "广告", adult: "成人内容", unsure: "拿不准" },
    sources: { model: "模型直接判断", review: "AI 复核" },
    parts: { text: "消息", name: "名字", bio: "简介", channel: "频道" },
    contents: { text: "消息", sticker: "表情包名称", contact: "名片上的名字" },
    contentPrefixes: { text: "", sticker: "[表情包] ", contact: "[名片] " },
    badges: { dismissed: "不是广告", banned: "已封禁", banFailed: "封禁失败", deleted: "已删除", deleteFailed: "删除失败", kept: "只记录" },
    // By what happened to the message, then to the sender.
    actions: {
      kept: { none: "只记录", banned: "已封禁", failed: "封禁失败" },
      deleted: { none: "已删除消息", banned: "已删除消息并封禁", failed: "已删除消息，封禁失败" },
      failed: { none: "删除消息失败", banned: "已封禁，删除消息失败", failed: "删除消息和封禁都失败" },
    },
    dismissed: "已标为“不是广告”",
  },
  en: {
    kinds: { ad: "Ad", adult: "Adult content", unsure: "Unsure" },
    sources: { model: "Model only", review: "AI review" },
    parts: { text: "Message", name: "Name", bio: "Bio", channel: "Channel" },
    contents: { text: "Message", sticker: "Sticker pack name", contact: "Contact name" },
    contentPrefixes: { text: "", sticker: "[Sticker] ", contact: "[Contact] " },
    badges: { dismissed: "Not an ad", banned: "Banned", banFailed: "Couldn't ban", deleted: "Deleted", deleteFailed: "Couldn't delete", kept: "Recorded only" },
    actions: {
      kept: { none: "Recorded only", banned: "Banned", failed: "Couldn't ban" },
      deleted: { none: "Message deleted", banned: "Message deleted and sender banned", failed: "Message deleted, couldn't ban the sender" },
      failed: {
        none: "Couldn't delete the message", banned: "Sender banned, couldn't delete the message", failed: "Couldn't delete the message or ban the sender",
      },
    },
    dismissed: "Marked as not an ad",
  },
};

export function adKindText(kind: AdRecord["kind"], lang: Language): string {
  return copy[lang].kinds[kind];
}

export function adSourceText(source: AdRecord["source"], lang: Language): string {
  return copy[lang].sources[source];
}

export function adPartText(part: AdPart, lang: Language): string {
  return copy[lang].parts[part];
}

export function adContentText(content: AdContent, lang: Language): string {
  return copy[lang].contents[content];
}

export function adActionText({ message, member, dismissed }: Pick<AdRecord, "message" | "member" | "dismissed">, lang: Language): string {
  return dismissed ? copy[lang].dismissed : copy[lang].actions[message][member];
}

// The strongest thing known about the record: an admin's correction, then the ban, then the deletion.
export function adBadge({ kind, message, member, dismissed }: Pick<AdRecord, "kind" | "message" | "member" | "dismissed">, lang: Language): Badge {
  const { badges, kinds } = copy[lang];
  if (dismissed) {
    return { text: badges.dismissed, tone: "ok" };
  }
  if (member !== "none") {
    return { text: member === "banned" ? badges.banned : badges.banFailed, tone: "warn" };
  }
  if (message !== "kept") {
    return { text: message === "deleted" ? badges.deleted : badges.deleteFailed, tone: "warn" };
  }
  return { text: kind === "unsure" ? kinds.unsure : badges.kept, tone: "muted" };
}

// More than a row can show. A screen reader reads out all of it.
const maxPreview = 100;

export function adPreview({ content, text }: Pick<AdRecord, "content" | "text">, lang: Language): string {
  return copy[lang].contentPrefixes[content] + [...text].slice(0, maxPreview).join("");
}

export function adSubtitle(record: Pick<AdRecord, "sent_at" | "content" | "text">, lang: Language): string {
  return `${clockText(record.sent_at)} · ${adPreview(record, lang)}`;
}
