export type DailyStats = {
  date: string;
  approved: number;
  declined: number;
  queued: number;
};

export function formatCount(count: number) {
  return count.toLocaleString("en-US");
}

// The server has already chosen the calendar date in its configured time zone.
export function weekday(date: string) {
  return new Date(date).getUTCDay();
}

export function summarize(days: readonly DailyStats[]) {
  let approved = 0;
  let declined = 0;
  let queued = 0;
  let peak = 0;
  for (const day of days) {
    approved += day.approved;
    declined += day.declined;
    queued += day.queued;
    peak = Math.max(peak, day.declined);
  }
  return { approved, declined, queued, peak };
}

const minBarPercent = 4;

export function barPercent(count: number, peak: number) {
  return count === 0 ? 0 : Math.max(minBarPercent, count / peak * 100);
}
