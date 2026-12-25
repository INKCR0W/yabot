import { useSignal } from "@preact/signals";
import { useEffect } from "preact/hooks";
import { tg } from "../../shared/tg";
import { Cell, FullPage, Section } from "../components";
import { ChatListCell } from "../components/chat-list-cell";
import type { ChatEntry } from "../components/chat-list-cell";
import { ListSkeleton } from "../components/loading";
import { GroupIcon } from "../icons";
import { applyLanguage, choiceLabel } from "../language";
import { loadMyChats } from "../my-chats";
import type { Page } from "../nav";
import { barPercent, formatCount, summarize, weekday } from "../stats";
import type { DailyStats } from "../stats";
import { useLoad, useNavigate } from "../store";
import { settingsText } from "../text";
import { LoadError } from "./common";

function StatsCard({ days }: { days: DailyStats[] }) {
  const text = settingsText();
  const today = days.length - 1;
  const selected = useSignal(today);
  const totals = summarize(days);
  const bars = days.map(({ date, declined }, index) => {
    const day = text.weekdays[weekday(date)]!;
    return {
      date,
      short: index === today ? text.today : day.slice(0, 2),
      label: index === today ? text.blockedToday : text.blockedOn(day),
      count: formatCount(declined),
      height: barPercent(declined, totals.peak),
    };
  });
  const current = bars[selected.value]!;

  return (
    <Section header={text.lastWeek}>
      <div class="stats-top">
        <div class="stats-headline">
          <span class="stats-label">{current.label}</span>
          <span class="stats-value">{current.count}</span>
        </div>
        <div class="stats-chart">
          {bars.map((bar, index) => (
            <button
              key={bar.date}
              type="button"
              class="stats-day"
              aria-pressed={selected.value === index}
              aria-label={`${bar.label} ${bar.count}`}
              onClick={() => { selected.value = index; }}
            >
              <span class="stats-track">
                {bar.height > 0 && <span class="stats-bar" style={{ height: `${bar.height}%` }} />}
              </span>
              <span class="stats-weekday">{bar.short}</span>
            </button>
          ))}
        </div>
      </div>
      <dl class="stats-totals">
        <div><dt>{text.approved}</dt><dd>{formatCount(totals.approved)}</dd></div>
        <div><dt>{text.blocked}</dt><dd>{formatCount(totals.declined)}</dd></div>
        <div><dt>{text.queued}</dt><dd>{formatCount(totals.queued)}</dd></div>
      </dl>
    </Section>
  );
}

export function ChatSection({ header, chats }: { header: string; chats: ChatEntry[] }) {
  const navigate = useNavigate();
  return (
    <Section header={header}>
      {chats.map(chat => (
        <ChatListCell
          key={chat.id}
          chat={chat}
          onClick={() => navigate({ type: "push", page: { kind: "chat", chatID: chat.id } })}
        />
      ))}
    </Section>
  );
}

export function HomePage({ page }: { page: Extract<Page, { kind: "home" }> }) {
  const text = settingsText();
  const { load, reload, refresh } = useLoad(loadMyChats, "home", undefined, page.shown);
  const navigate = useNavigate();

  useEffect(() => tg.onActivated(() => void refresh()), []);
  // Not part of the request: an answer that arrives after the user left must not undo a language they saved since.
  useEffect(() => load.subscribe(state => {
    if (state.status === "ready") {
      applyLanguage(state.data.language);
    }
  }), [load]);

  const state = load.value;
  if (state.status === "loading") {
    return <ListSkeleton rows={4} stats header={text.myChats} />;
  }
  if (state.status === "error") {
    return <LoadError message={state.message} onRetry={reload} />;
  }

  page.shown = state.data;
  const { chats, shared, maintainer, classifier = false, language = "", stats } = state.data;
  return (
    <>
      {stats && <StatsCard days={stats.days} />}
      {chats.length === 0 && shared.length === 0 && <FullPage icon={<GroupIcon />} title={text.emptyTitle} message={text.emptyHint} />}
      {chats.length > 0 && <ChatSection header={text.myChats} chats={chats} />}
      {shared.length > 0 && <ChatSection header={text.sharedChats} chats={shared} />}
      <Section header={text.other}>
        <Cell
          title={text.language}
          value={choiceLabel(language, text)}
          chevron
          onClick={() => navigate({ type: "push", page: { kind: "language", current: language } })}
        />
        <Cell title={text.myData} chevron onClick={() => navigate({ type: "push", page: { kind: "myData" } })} />
        {maintainer && (
          <Cell title={text.maintainer} chevron onClick={() => navigate({ type: "push", page: { kind: "maintainer", hasClassifier: classifier } })} />
        )}
      </Section>
    </>
  );
}
