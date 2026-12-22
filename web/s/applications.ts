import type { Language } from "../shared/lang";
import type { SettingsResponse } from "./schema/types";

export type Application = {
  id: number;
  status: string;
  reason: string;
  // What stopped the verification page. Shown only when reason is client_failed.
  client_error?: string;
  // "query" when missing.
  mode?: "query" | "private";
  // Unix milliseconds.
  requested_at: number;
};

// next is empty when there are no more entries.
export type ApplicationPage = { entries: Application[]; next: string; retention_days: number };

export type ApplicationFilter = "all" | "approved" | "declined" | "other";

export const applicationFilters: readonly ApplicationFilter[] = ["all", "approved", "declined", "other"];

// The query string of one page; before is null for the first page.
export function applicationsQuery(filter: ApplicationFilter, before: string | null): string {
  const query = new URLSearchParams();
  if (filter !== "all") {
    query.set("status", filter);
  }
  if (before !== null) {
    query.set("before", before);
  }
  const encoded = query.toString();
  return encoded && `?${encoded}`;
}

export type StatusTone = "live" | "ok" | "warn" | "muted";

const copy = {
  zh: {
    today: "今天",
    yesterday: "昨天",
    privateChat: "私信验证",
    joinRequestPage: "申请页",
    statuses: {
      verifying: "验证中",
      approved: "已通过",
      declined: "已拒绝",
      queued: "转交管理员",
      missed: "未处理",
      superseded: "已作废",
      expired: "已过期",
      withdrawn: "已撤回",
      failed: "未完成",
    },
    reasons: {
      verified: "验证通过",
      blacklisted: "黑名单",
      degraded: "群状态异常",
      disabled: "关闭了验证",
      raid: "申请激增",
      chat_limit: "达到验证人数上限",
      verify_failed: "验证失败",
      attempts_exhausted: "用完尝试次数",
      verifier_error: "验证服务故障",
      client_failed: "无法验证",
      timeout: "超时未完成",
      cooldown: "冷却期内",
      admin_handled: "管理员处理",
      chat_closed: "群已不可用",
      bot_lost_rights: "bot 失去权限",
      error: "处理出错",
    },
    clientErrors: {
      script_timeout: "无法验证：验证组件加载超时",
      widget_timeout: "无法验证：验证组件没有响应",
      load_error: "无法验证：验证组件加载失败",
      unsupported: "无法验证：设备不支持",
      not_in_telegram: "无法验证：不是在 Telegram 里打开的",
    },
    turnstileError: (code: string) => `无法验证：Turnstile 错误 ${code}`,
    // Shown when these statuses carry no reason.
    statusNotes: {
      missed: "来不及处理",
      superseded: "又申请了一次",
    },
  },
  en: {
    today: "Today",
    yesterday: "Yesterday",
    privateChat: "Private chat",
    joinRequestPage: "Join request page",
    statuses: {
      verifying: "Verifying",
      approved: "Approved",
      declined: "Declined",
      queued: "Sent to admins",
      missed: "Not handled",
      superseded: "Superseded",
      expired: "Expired",
      withdrawn: "Withdrawn",
      failed: "Not completed",
    },
    reasons: {
      verified: "Verified",
      blacklisted: "Blacklisted",
      degraded: "Group needs attention",
      disabled: "Verification off",
      raid: "Request flood",
      chat_limit: "Verification limit reached",
      verify_failed: "Verification failed",
      attempts_exhausted: "Out of attempts",
      verifier_error: "Verification service error",
      client_failed: "Couldn't verify",
      timeout: "Timed out",
      cooldown: "In cooldown",
      admin_handled: "Handled by an admin",
      chat_closed: "Group unavailable",
      bot_lost_rights: "Bot lost permissions",
      error: "Processing error",
    },
    clientErrors: {
      script_timeout: "Couldn't verify: verification timed out while loading",
      widget_timeout: "Couldn't verify: verification didn't respond",
      load_error: "Couldn't verify: verification failed to load",
      unsupported: "Couldn't verify: device not supported",
      not_in_telegram: "Couldn't verify: not opened in Telegram",
    },
    turnstileError: (code: string) => `Couldn't verify: Turnstile error ${code}`,
    statusNotes: {
      missed: "Not handled in time",
      superseded: "Applied again",
    },
  },
};

const tones: Record<string, StatusTone | undefined> = {
  verifying: "live",
  approved: "ok",
  declined: "warn",
};

function lookup(table: Record<string, string>, key: string): string | undefined {
  return Object.prototype.hasOwnProperty.call(table, key) ? table[key] : undefined;
}

// An unknown status has no label, and its badge is left out.
export function statusLabel(status: string, lang: Language): { text: string; tone: StatusTone } | undefined {
  const text = lookup(copy[lang].statuses, status);
  return text === undefined ? undefined : { text, tone: tones[status] ?? "muted" };
}

// An unknown reason is not shown; an unknown client error leaves the plain reason.
export function reasonText(
  { status, reason, client_error: clientError = "" }: Pick<Application, "status" | "reason" | "client_error">,
  lang: Language,
): string | undefined {
  const strings = copy[lang];
  if (reason === "client_failed") {
    return /^\d{6}$/.test(clientError)
      ? strings.turnstileError(clientError)
      : lookup(strings.clientErrors, clientError) ?? strings.reasons.client_failed;
  }
  return reason ? lookup(strings.reasons, reason) : lookup(strings.statusNotes, status);
}

export function modeText(mode: Application["mode"], lang: Language): string {
  return mode === "private" ? copy[lang].privateChat : copy[lang].joinRequestPage;
}

const pad = (value: number) => String(value).padStart(2, "0");

export function clockText(time: number): string {
  const date = new Date(time);
  return `${pad(date.getHours())}:${pad(date.getMinutes())}`;
}

// The row title is the applicant's name, looked up separately.
export function applicationSubtitle(entry: Application, lang: Language): string {
  const parts = [clockText(entry.requested_at), entry.mode === "private" ? copy[lang].privateChat : undefined, reasonText(entry, lang)];
  return parts.filter(Boolean).join(" · ");
}

function dayKey(date: Date) {
  return `${date.getFullYear()}-${date.getMonth()}-${date.getDate()}`;
}

export function dayLabel(time: number, now: Date, lang: Language): string {
  const date = new Date(time);
  const yesterday = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1);
  if (dayKey(date) === dayKey(now)) {
    return copy[lang].today;
  }
  if (dayKey(date) === dayKey(yesterday)) {
    return copy[lang].yesterday;
  }
  return lang === "zh"
    ? `${date.getMonth() + 1}月${date.getDate()}日`
    : new Intl.DateTimeFormat("en", { month: "short", day: "numeric" }).format(date);
}

export type ApplicationDay = { label: string; entries: Application[] };

// Groups by local day in the order the days first appear; entries keep the server's order within a day.
export function groupByDay(entries: readonly Application[], now: Date, lang: Language): ApplicationDay[] {
  const days = new Map<string, ApplicationDay>();
  for (const entry of entries) {
    const key = dayKey(new Date(entry.requested_at));
    let day = days.get(key);
    if (!day) {
      day = { label: dayLabel(entry.requested_at, now, lang), entries: [] };
      days.set(key, day);
    }
    day.entries.push(entry);
  }
  return [...days.values()];
}

export function appendPage(current: ApplicationPage, page: ApplicationPage): ApplicationPage {
  return { ...page, entries: [...current.entries, ...page.entries] };
}

// The saved retention of the join request settings, when the settings carry it.
export function historyDays(settings: SettingsResponse): number | undefined {
  const value = settings.specs.find(spec => spec.feature === "guard")?.values.history_days;
  if (typeof value !== "string" || !/^\d+$/.test(value)) {
    return undefined;
  }
  const days = Number(value);
  return Number.isSafeInteger(days) && days > 0 ? days : undefined;
}
