import { useCallback, useContext, useEffect, useMemo, useRef, useState } from "preact/hooks";
import { language } from "../../shared/lang";
import { tg } from "../../shared/tg";
import { appendPage, applicationFilters, applicationsQuery, applicationSubtitle, groupByDay, statusLabel } from "../applications";
import type { Application, ApplicationFilter, ApplicationPage } from "../applications";
import { Cell, FullPage, Section } from "../components";
import { ListSkeleton, MoreCell, NameTitle, RefreshFailed } from "../components/loading";
import { errorKind } from "../errors";
import { CloseIcon, ListIcon } from "../icons";
import { createNames, namesPath } from "../names";
import type { Names, NamesResponse } from "../names";
import { createPager } from "../pager";
import type { Pager } from "../pager";
import { peerTitle } from "../peer-list";
import { call, chatPath, EntryContext, isTop, useNavigate } from "../store";
import { settingsText } from "../text";
import { ApplicantSheet } from "./applicant";
import { LoadError, PageTitle } from "./common";

const firstPageRows = 8;

const searchDelayMs = 400;

// Fits the longest full name.
const maxSearchLength = 129;

type ApplicationsPageProps = { chatID: number; canEditSettings: boolean; initialFilter: ApplicationFilter | undefined };

export function ApplicationsPage({ chatID, canEditSettings, initialFilter = "all" }: ApplicationsPageProps) {
  const text = settingsText();
  const origin = useContext(EntryContext);
  const navigate = useNavigate();
  const [filter, setFilter] = useState<ApplicationFilter>(initialFilter);
  const [typed, setTyped] = useState("");
  const [search, setSearch] = useState("");
  const [opened, setOpened] = useState<Application>();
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
  const currentPager = useRef<Pager<ApplicationPage, string> | undefined>(undefined);
  const pager = useMemo((): Pager<ApplicationPage, string> => createPager<ApplicationPage, string>({
    fetch: (before) => call<ApplicationPage>("GET", chatPath(chatID, `/applications${applicationsQuery(filter, search, before)}`)),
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
  const names = useMemo(() => createNames((ids, signal) =>
    call<NamesResponse>("GET", namesPath(chatPath(chatID, "/names"), ids), undefined, undefined, signal)), [chatID]);
  useEffect(() => names.dispose, [names]);

  useEffect(() => {
    void pager.load(null);
    return tg.onActivated(() => void pager.load(null));
  }, [pager]);

  return (
    <>
      <div inert={opened !== undefined}>
        <PageTitle>{text.applications}</PageTitle>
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
        <div class="app-filter" role="group" aria-label={text.applications}>
          {applicationFilters.map(option => (
            <button key={option} type="button" aria-pressed={option === filter} onClick={() => setFilter(option)}>
              {text.applicationFilters[option]}
            </button>
          ))}
        </div>
        <ApplicationList canEditSettings={canEditSettings} key={`${filter} ${search}`} pager={pager} names={names} filtered={filter !== "all"} searching={search !== ""} onOpen={(entry, row) => {
          opener.current = row;
          setOpened(entry);
        }} />
      </div>
      {opened && (
        <ApplicantSheet key={`${opened.id}-${opened.requested_at}`} chatID={chatID} canEditSettings={canEditSettings} entry={opened}
          listName={opened.name || names.names.value.get(opened.id)?.name} onClose={closeDetail} onChanged={() => void currentPager.current?.load(null)} />
      )}
    </>
  );
}

type ApplicationListProps = {
  canEditSettings: boolean;
  pager: Pager<ApplicationPage, string>;
  names: Names;
  filtered: boolean;
  searching: boolean;
  onOpen: (entry: Application, row: HTMLElement) => void;
};

function ApplicationList({ canEditSettings, pager, names, filtered, searching, onOpen }: ApplicationListProps) {
  const text = settingsText();
  const lang = language();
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
  const days = groupByDay(current.entries, new Date(), lang);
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
          : <FullPage icon={<ListIcon />} title={text.noApplications} message={text.noApplicationsHint(current.retention_days)} />)}
        {days.map((day, index) => {
          const last = index === days.length - 1;
          return (
            <Section key={day.label} header={day.label} footer={last ? text.applicationsFooter(current.retention_days, canEditSettings) : undefined}>
              {day.entries.map(entry => {
                const status = statusLabel(entry.status, lang);
                return (
                  <Cell
                    key={`${entry.id}-${entry.requested_at}`}
                    title={entry.name
                      ? peerTitle({ id: entry.id, name: entry.name, username: entry.username ?? "" })
                      : <NameTitle id={entry.id} names={names} />}
                    subtitle={applicationSubtitle(entry, lang)}
                    ellipsis
                    value={status && <span class="settings-badge" data-tone={status.tone}>{status.text}</span>}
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
