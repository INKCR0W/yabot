import type { Language } from "../shared/lang";

// next is empty when there are no more entries.
export type RecordPage<E> = { entries: E[]; next: string; retention_days: number };

export type RecordDay<E> = { label: string; entries: E[] };

export type Badge = { text: string; tone: "live" | "ok" | "warn" | "muted" };

const copy = {
  zh: { today: "今天", yesterday: "昨天" },
  en: { today: "Today", yesterday: "Yesterday" },
};

// The query string of one page; before is null for the first page.
export function recordsQuery(filterName: string, filter: string, search: string, before: string | null): string {
  const query = new URLSearchParams();
  if (filter !== "all") {
    query.set(filterName, filter);
  }
  if (search) {
    query.set("search", search);
  }
  if (before !== null) {
    query.set("before", before);
  }
  const encoded = query.toString();
  return encoded && `?${encoded}`;
}

const pad = (value: number) => String(value).padStart(2, "0");

export function clockText(time: number): string {
  const date = new Date(time);
  return `${pad(date.getHours())}:${pad(date.getMinutes())}`;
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

export function dayTimeText(time: number, now: Date, lang: Language): string {
  return `${dayLabel(time, now, lang)} ${clockText(time)}`;
}

// Groups by local day in the order the days first appear; entries keep the server's order within a day.
export function groupRecordsByDay<E>(
  entries: readonly E[], timeOf: (entry: E) => number, now: Date, lang: Language,
): RecordDay<E>[] {
  const days = new Map<string, RecordDay<E>>();
  for (const entry of entries) {
    const time = timeOf(entry);
    const key = dayKey(new Date(time));
    let day = days.get(key);
    if (!day) {
      day = { label: dayLabel(time, now, lang), entries: [] };
      days.set(key, day);
    }
    day.entries.push(entry);
  }
  return [...days.values()];
}

export function appendPage<E>(current: RecordPage<E>, page: RecordPage<E>): RecordPage<E> {
  return { ...page, entries: [...current.entries, ...page.entries] };
}
