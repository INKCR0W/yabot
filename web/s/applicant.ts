import type { Language } from "../shared/lang";
import { clockText, dayLabel } from "./applications";
import type { Application } from "./applications";

export type MemberStatus = "creator" | "administrator" | "member" | "restricted" | "left" | "kicked";

// Looked up from Telegram when the sheet opens; any field may be missing.
export type ApplicantProfile = {
  first_name?: string;
  last_name?: string;
  // As Telegram lists them; the first one is used for the avatar and the link.
  usernames?: string[];
  is_premium?: boolean;
  // IETF language tag.
  language?: string;
  status?: MemberStatus;
  // Unix milliseconds; when a restriction or ban ends.
  until?: number;
  // The admin's custom title.
  title?: string;
  bio?: string;
  birthdate?: { day: number; month: number; year?: number };
  personal_chat?: { title: string; username?: string };
  rating?: number;
  dc?: number;
};

// applications: the active one first, then newest first.
export type ApplicantDetail = {
  id: number;
  applications: Application[];
  retention_days: number;
  profile: ApplicantProfile | null;
  // Whether the applicant is on this group's blacklist.
  blacklisted: boolean;
};

// All but target_admin leave the applicant on the blacklist; only removed and absent confirm they are out of the group.
export type BanOutcome = "removed" | "absent" | "no_permission" | "not_removed" | "unconfirmed" | "target_admin";

export function banFailed(outcome: BanOutcome): boolean {
  return outcome !== "removed" && outcome !== "absent";
}

// The group owner and admins cannot be banned, but can still be taken off the blacklist.
export function blacklistAction({ blacklisted, profile }: Pick<ApplicantDetail, "blacklisted" | "profile">): "ban" | "remove" | undefined {
  if (blacklisted) {
    return "remove";
  }
  return profile?.status === "creator" || profile?.status === "administrator" ? undefined : "ban";
}

const copy = {
  zh: {
    statuses: {
      creator: "群主",
      administrator: "管理员",
      member: "成员",
      restricted: "受限",
      left: "不在群里",
      kicked: "已封禁",
    },
    adminTitle: (title: string) => `管理员（${title}）`,
    until: (date: string) => `，到 ${date}`,
    forever: "，永久",
    regions: { 1: "美洲", 2: "欧洲", 3: "美洲", 4: "欧洲", 5: "亚洲" } as Record<number, string>,
    inferred: "（推断）",
    level: (level: number) => `${level} 级`,
  },
  en: {
    statuses: {
      creator: "Owner",
      administrator: "Admin",
      member: "Member",
      restricted: "Restricted",
      left: "Not in the group",
      kicked: "Banned",
    },
    adminTitle: (title: string) => `Admin (${title})`,
    until: (date: string) => ` until ${date}`,
    forever: ", permanently",
    regions: { 1: "Americas", 2: "Europe", 3: "Americas", 4: "Europe", 5: "Asia" } as Record<number, string>,
    inferred: " (inferred)",
    level: (level: number) => `Level ${level}`,
  },
};

export function fullName(profile: Pick<ApplicantProfile, "first_name" | "last_name">): string {
  return [profile.first_name, profile.last_name].filter(Boolean).join(" ");
}

export function avatarLetter(name: string): string {
  const first = Array.from(name.trim())[0];
  return first === undefined ? "#" : first.toUpperCase();
}

export function avatarURL(username: string): string {
  return `https://t.me/i/userpic/320/${encodeURIComponent(username)}.jpg`;
}

function formatDate(date: Date, withYear: boolean, lang: Language): string {
  if (lang === "zh") {
    const day = `${date.getMonth() + 1}月${date.getDate()}日`;
    return withYear ? `${date.getFullYear()}年${day}` : day;
  }
  return new Intl.DateTimeFormat("en", { month: "short", day: "numeric", year: withYear ? "numeric" : undefined }).format(date);
}

export function untilText(until: number, now: Date, lang: Language): string {
  const date = new Date(until);
  return formatDate(date, date.getFullYear() !== now.getFullYear(), lang);
}

export function birthdateText({ day, month, year }: NonNullable<ApplicantProfile["birthdate"]>, lang: Language): string {
  // A leap year, so 29 February without a year stays a valid date.
  return formatDate(new Date(year ?? 2000, month - 1, day), year !== undefined, lang);
}

// The applicant's standing in the group; danger when they are no longer in it.
export function memberStatusText(
  { status, until, title }: Pick<ApplicantProfile, "status" | "until" | "title">,
  now: Date,
  lang: Language,
): { text: string; danger: boolean } | undefined {
  const strings = copy[lang];
  if (status === undefined || !Object.prototype.hasOwnProperty.call(strings.statuses, status)) {
    return undefined;
  }
  let text: string = strings.statuses[status];
  if (status === "administrator" && title) {
    text = strings.adminTitle(title);
  } else if (status === "kicked") {
    text += until === undefined ? strings.forever : strings.until(untilText(until, now, lang));
  } else if (status === "restricted" && until !== undefined) {
    text += strings.until(untilText(until, now, lang));
  }
  return { text, danger: status === "left" || status === "kicked" };
}

// The data center stores the profile photo, so the region is only an inference about the account.
export function dcText(dc: number, lang: Language): string {
  const strings = copy[lang];
  const region = strings.regions[dc];
  return region === undefined ? `DC${dc}${strings.inferred}` : `DC${dc} · ${region}${strings.inferred}`;
}

export function ratingText(level: number, lang: Language): string {
  return copy[lang].level(level);
}

// The language's name in the UI language followed by the tag, or the tag alone when it has no name.
export function languageText(tag: string, lang: Language): string {
  let name: string | undefined;
  try {
    name = new Intl.DisplayNames([lang], { type: "language", fallback: "none" }).of(tag);
  } catch {
    return tag;
  }
  return name && name.toLowerCase() !== tag.toLowerCase() ? `${name} · ${tag}` : tag;
}

export function requestedText(time: number, now: Date, lang: Language): string {
  return `${dayLabel(time, now, lang)} ${clockText(time)}`;
}

// Finds the opened row in the fresh history. The list may be older than the
// history, so a request that has since closed is matched by its time alone
// when that is unambiguous; applications delivered in one batch share a time.
export function currentApplication(entry: Application, applications: Application[]): number {
  const exact = applications.findIndex(application =>
    application.requested_at === entry.requested_at && application.status === entry.status);
  if (exact >= 0) {
    return exact;
  }
  const sameTime = (application: Application) => application.requested_at === entry.requested_at;
  const first = applications.findIndex(sameTime);
  return applications.filter(sameTime).length === 1 ? first : -1;
}
