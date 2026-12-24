import type { Language } from "../shared/lang";
import { clockText, groupRecordsByDay, recordsQuery } from "./records";
import type { Badge, RecordDay, RecordPage } from "./records";

export type Application = {
  id: number;
  // The name and username at the time of the request; missing in records older than their storage.
  name?: string;
  username?: string;
  status: string;
  reason: string;
  // What stopped the verification page. Shown only when reason is client_failed.
  client_error?: string;
  // "query" when missing.
  mode?: "query" | "private";
  // Unix milliseconds.
  requested_at: number;
};

export type ApplicationPage = RecordPage<Application>;

export type ApplicationFilter = "all" | "approved" | "declined" | "missed" | "other";

export const applicationFilters: readonly ApplicationFilter[] = ["all", "approved", "declined", "missed", "other"];

export function applicationsQuery(filter: ApplicationFilter, search: string, before: string | null): string {
  return recordsQuery("status", filter, search, before);
}

const copy = {
  zh: {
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
      ad_name: "名字像广告",
      ad_bio: "简介像广告",
      timeout: "超时未完成",
      timeout_unopened: "未打开验证页",
      timeout_opened: "打开后超时",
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
    privateChat: "Private chat",
    joinRequestPage: "Join request page",
    statuses: {
      verifying: "Verifying",
      approved: "Approved",
      declined: "Declined",
      queued: "Sent to admins",
      missed: "Missed",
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
      ad_name: "Name looks like an ad",
      ad_bio: "Bio looks like an ad",
      timeout: "Timed out",
      timeout_unopened: "Never opened",
      timeout_opened: "Opened, timed out",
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

const tones: Record<string, Badge["tone"] | undefined> = {
  verifying: "live",
  approved: "ok",
  declined: "warn",
};

function lookup(table: Record<string, string>, key: string): string | undefined {
  return Object.prototype.hasOwnProperty.call(table, key) ? table[key] : undefined;
}

// An unknown status has no label, and its badge is left out.
export function statusLabel(status: string, lang: Language): Badge | undefined {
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

// The row title is the applicant's name, looked up separately.
export function applicationSubtitle(entry: Application, lang: Language): string {
  const parts = [clockText(entry.requested_at), entry.mode === "private" ? copy[lang].privateChat : undefined, reasonText(entry, lang)];
  return parts.filter(Boolean).join(" · ");
}

export function groupByDay(entries: readonly Application[], now: Date, lang: Language): RecordDay<Application>[] {
  return groupRecordsByDay(entries, entry => entry.requested_at, now, lang);
}
