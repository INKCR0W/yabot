import type { ComponentChildren, VNode } from "preact";
import { useCallback, useContext, useEffect, useMemo, useRef, useState } from "preact/hooks";
import { language } from "../../shared/lang";
import type { Language } from "../../shared/lang";
import { tg } from "../../shared/tg";
import { Cell, FullPage, Section } from "../components";
import { ListSkeleton, MoreCell, RefreshFailed } from "../components/loading";
import { errorKind } from "../errors";
import { CloseIcon, ListIcon } from "../icons";
import { createPager } from "../pager";
import type { Pager } from "../pager";
import { appendPage } from "../records";
import type { Badge, RecordDay, RecordPage } from "../records";
import { call, chatPath, EntryContext, isTop, useNavigate } from "../store";
import { settingsText } from "../text";
import { LoadError, PageTitle } from "./common";

const firstPageRows = 8;

const searchDelayMs = 400;

// Fits the longest full name.
const maxSearchLength = 129;

type RecordRow = { key: string | number; title: ComponentChildren; subtitle: string; badge: Badge | undefined };

// footer and emptyHint take the number of days records are kept.
type RecordListOptions<E> = {
  groupByDay: (entries: readonly E[], now: Date, lang: Language) => RecordDay<E>[];
  row: (entry: E) => RecordRow;
  ellipsis: true | "all";
  footer: (days: number) => string;
  emptyTitle: string;
  emptyHint: (days: number) => string;
};

type RecordsPageProps<E, F extends string> = {
  chatID: number;
  title: string;
  filters: readonly F[];
  filterLabels: Record<F, string>;
  initialFilter: F;
  // The request path of one page, below the chat.
  path: (filter: F, search: string, before: string | null) => string;
  list: RecordListOptions<E>;
  // close keeps its identity for the life of the sheet.
  sheet: (opened: E, close: () => void, reload: () => void) => VNode;
};

export function RecordsPage<E, F extends string>({
  chatID, title, filters, filterLabels, initialFilter, path, list, sheet,
}: RecordsPageProps<E, F>) {
  const text = settingsText();
  const origin = useContext(EntryContext);
  const navigate = useNavigate();
  const [filter, setFilter] = useState<F>(initialFilter);
  const [typed, setTyped] = useState("");
  const [search, setSearch] = useState("");
  const [opened, setOpened] = useState<E>();
  const searchInput = useRef<HTMLInputElement>(null);
  // The row that opened the sheet; it gets focus back when the sheet closes.
  const opener = useRef<HTMLElement | null>(null);
  const closeDetail = useCallback(() => setOpened(undefined), []);

  useEffect(() => {
    if (!opened && opener.current) {
      opener.current.focus({ preventScroll: true });
      opener.current = null;
    }
  }, [opened]);

  useEffect(() => {
    const timer = setTimeout(() => setSearch(typed.trim()), searchDelayMs);
    return () => clearTimeout(timer);
  }, [typed]);

  // Each filter and search has its own pager; a late response of a previous one neither shows nor navigates.
  const currentPager = useRef<Pager<RecordPage<E>, string> | undefined>(undefined);
  const pager = useMemo((): Pager<RecordPage<E>, string> => createPager<RecordPage<E>, string>({
    fetch: (before) => call<RecordPage<E>>("GET", chatPath(chatID, path(filter, search, before))),
    append: appendPage,
    active: () => isTop(origin) && currentPager.current === pager,
    handled: (failure) => {
      if (errorKind(failure) === "forbidden") {
        navigate({ type: "claim", chatID });
        return true;
      }
      return failure.status === 401;
    },
  }), [chatID, filter, search]);
  currentPager.current = pager;

  useEffect(() => {
    void pager.load(null);
    return tg.onActivated(() => void pager.load(null));
  }, [pager]);

  return (
    <>
      <div inert={opened !== undefined}>
        <PageTitle>{title}</PageTitle>
        <div class="app-search">
          <input class="settings-text-input settings-peer-search" type="text" enterkeyhint="search" maxLength={maxSearchLength}
            aria-label={text.searchPeople} placeholder={text.searchPeople} value={typed} ref={searchInput}
            onInput={(event) => setTyped(event.currentTarget.value)}
            onKeyDown={(event) => {
              // Closes the on-screen keyboard over the results.
              if (event.key === "Enter" && !event.isComposing) {
                event.currentTarget.blur();
              }
            }} />
          {typed && (
            <button class="app-search-clear" type="button" aria-label={text.clearSearch} onClick={() => {
              setTyped("");
              setSearch("");
              searchInput.current?.focus();
            }}><CloseIcon /></button>
          )}
        </div>
        <div class="app-filter" role="group" aria-label={title}>
          {filters.map(option => (
            <button key={option} type="button" aria-pressed={option === filter} onClick={() => setFilter(option)}>
              {filterLabels[option]}
            </button>
          ))}
        </div>
        <RecordList {...list} key={`${filter} ${search}`} pager={pager} filtered={filter !== "all"} searching={search !== ""} onOpen={(entry, row) => {
          opener.current = row;
          setOpened(entry);
        }} />
      </div>
      {opened && sheet(opened, closeDetail, () => void currentPager.current?.load(null))}
    </>
  );
}

type RecordListProps<E> = RecordListOptions<E> & {
  pager: Pager<RecordPage<E>, string>;
  filtered: boolean;
  searching: boolean;
  onOpen: (entry: E, row: HTMLElement) => void;
};

function RecordList<E>({
  groupByDay, row, ellipsis, footer, emptyTitle, emptyHint, pager, filtered, searching, onOpen,
}: RecordListProps<E>) {
  const text = settingsText();
  const skeletonShown = useRef(false);
  const current = pager.page.value;
  const firstError = pager.firstError.value;
  if (!current) {
    return firstError === undefined
      ? <ListSkeleton rows={firstPageRows} badge shown={skeletonShown} />
      : <LoadError message={firstError} onRetry={() => void pager.load(null)} />;
  }

  const loading = pager.loading.value;
  const moreError = pager.moreError.value;
  const more = moreError?.cursor ?? (current.next || undefined);
  const days = groupByDay(current.entries, new Date(), language());
  return (
    <>
      {pager.refreshError.value !== undefined && <RefreshFailed onRetry={() => void pager.load(null)} disabled={loading !== undefined} />}
      <div class={skeletonShown.current ? "settings-fade-in" : undefined}>
        {days.length === 0 && more === undefined && (filtered || searching
          ? (
            <div role="status">
              <FullPage icon={<ListIcon />} title={text.noMatchingApplications} message={searching ? text.searchHint : undefined} />
            </div>
          )
          : <FullPage icon={<ListIcon />} title={emptyTitle} message={emptyHint(current.retention_days)} />)}
        {days.map((day, index) => {
          const last = index === days.length - 1;
          return (
            <Section key={day.label} header={day.label} footer={last ? footer(current.retention_days) : undefined}>
              {day.entries.map(entry => {
                const { key, title, subtitle, badge } = row(entry);
                return (
                  <Cell
                    key={key}
                    title={title}
                    subtitle={subtitle}
                    ellipsis={ellipsis}
                    value={badge && <span class="settings-badge" data-tone={badge.tone}>{badge.text}</span>}
                    onClick={(event) => onOpen(entry, event.currentTarget)}
                  />
                );
              })}
              {last && more !== undefined && <MoreCell loading={loading === "more"} failed={moreError !== undefined}
                disabled={loading !== undefined} badge auto onClick={() => void pager.load(more)} />}
              {last && moreError !== undefined && loading !== "more" &&
                <p class="settings-field-error" role="alert">{moreError.message}</p>}
            </Section>
          );
        })}
      </div>
    </>
  );
}
