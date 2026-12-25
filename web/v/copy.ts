import type { Outcome } from "./machine";

export type Copy = {
  loading: string;
  join: (title: string) => string;
  hint: string;
  retryHint: string;
  slowHint: string;
  attempt: (attempt: number, max: number) => string;
  remaining: string;
  checking: string;
  footnote: string;
  passed: [string, string];
  deciding: [string, string];
  results: Record<Outcome, [string, string]>;
  adProfile: string;
  clientFail: string;
  clientFailResults: { declined: string; queued: string };
  errorTitle: string;
  endedTitle: string;
  reopen: [string, string];
  close: string;
  retry: string;
};

export const copies: Record<"zh" | "en", Copy> = {
  zh: {
    loading: "正在加载验证页面",
    join: (title) => title ? `加入「${title}」` : "入群验证",
    hint: "完成验证后，申请会自动处理。",
    retryHint: "未通过，请重试。",
    slowHint: "验证组件还没有加载出来，请检查网络后重试。",
    attempt: (attempt, max) => `第 ${attempt}/${max} 次 · `,
    remaining: "剩余时间 ",
    checking: "正在核验…",
    footnote: "由 Cloudflare 提供安全保护",
    passed: ["验证通过", "正在加入群组…"],
    deciding: ["正在处理你的申请", "稍后重新打开可查看结果。"],
    results: {
      approved: ["验证通过", "申请已通过。"],
      declined: ["申请未通过", "入群申请已被拒绝。"],
      queued: ["等待管理员审核", "申请已交给群管理员。"],
      expired: ["申请已过期", "如需加入，请重新申请。"],
      error: ["申请已结束", "如需加入，请重新申请。"],
    },
    adProfile: "你的名字或简介像广告。修改后请等 2 分钟再申请。",
    clientFail: "验证无法完成",
    clientFailResults: {
      declined: "验证组件无法在此设备上运行，申请未通过。",
      queued: "验证组件无法在此设备上运行，申请已交给群管理员。",
    },
    errorTitle: "暂时无法处理",
    endedTitle: "申请已结束",
    reopen: ["请重新打开", "登录已过期，请关闭后重新打开。"],
    close: "关闭",
    retry: "重试",
  },
  en: {
    loading: "Loading verification…",
    join: (title) => title ? `Join “${title}”` : "Verify to join",
    hint: "Complete the check and your request will be handled automatically.",
    retryHint: "Not passed. Try again.",
    slowHint: "The check hasn't loaded yet. Check your connection and try again.",
    attempt: (attempt, max) => `Attempt ${attempt}/${max} · `,
    remaining: "Time left ",
    checking: "Checking…",
    footnote: "Protected by Cloudflare",
    passed: ["Verified", "Joining the group…"],
    deciding: ["Processing your request", "Reopen later to see the result."],
    results: {
      approved: ["Verified", "Your request was approved."],
      declined: ["Request declined", "Your join request was declined."],
      queued: ["Waiting for review", "Your request was sent to the group admins."],
      expired: ["Request expired", "Send a new join request to try again."],
      error: ["Request closed", "Send a new join request to try again."],
    },
    adProfile: "Your name or bio looks like an ad. After changing it, wait 2 minutes before you request again.",
    clientFail: "Verification unavailable",
    clientFailResults: {
      declined: "The check can't run on this device. Your request was declined.",
      queued: "The check can't run on this device. Your request was sent to the group admins.",
    },
    errorTitle: "Can't continue right now",
    endedTitle: "Request closed",
    reopen: ["Reopen the app", "Your session has expired. Close and reopen the app."],
    close: "Close",
    retry: "Retry",
  },
};
