import { useCallback, useContext, useEffect, useMemo, useRef, useState } from "preact/hooks";
import { language } from "../../shared/lang";
import { tg } from "../../shared/tg";
import { appendPage, applicationSubtitle, groupByDay, statusLabel } from "../applications";
import type { Application, ApplicationPage } from "../applications";
import { Cell, FullPage, Section } from "../components";
import { ListSkeleton, MoreCell, NameTitle, RefreshFailed } from "../components/loading";
import { errorKind } from "../errors";
import { ListIcon } from "../icons";
import { createNames, namesPath } from "../names";
import type { NamesResponse } from "../names";
import { createPager } from "../pager";
import { call, chatPath, EntryContext, isTop, useNavigate } from "../store";
import { settingsText } from "../text";
import { ApplicantSheet } from "./applicant";
import { LoadError, PageTitle } from "./common";

const firstPageRows = 8;

export function ApplicationsPage({ chatID }: { chatID: number }) {
  const text = settingsText();
  const lang = language();
  const origin = useContext(EntryContext);
  const navigate = useNavigate();
  const skeletonShown = useRef(false);
  const [opened, setOpened] = useState<Application>();
  // The row that opened the sheet; it gets focus back when the sheet closes.
  const opener = useRef<HTMLElement | null>(null);
  const closeDetail = useCallback(() => setOpened(undefined), []);

  useEffect(() => {
    if (!opened && opener.current) {
      opener.current.focus({ preventScroll: true });
      opener.current = null;
    }
  }, [opened]);

  const { pager, names } = useMemo(() => {
    const pager = createPager<ApplicationPage, string>({
      fetch: (before) => call<ApplicationPage>("GET",
        chatPath(chatID, `/applications${before === null ? "" : `?before=${encodeURIComponent(before)}`}`)),
      append: appendPage,
      active: () => isTop(origin),
      handled: (failure) => {
        if (errorKind(failure) === "forbidden") {
          navigate({ type: "claim", chatID });
          return true;
        }
        return failure.status === 401;
      },
    });
    const names = createNames((ids, signal) =>
      call<NamesResponse>("GET", namesPath(chatPath(chatID, "/names"), ids), undefined, undefined, signal));
    return { pager, names };
  }, [chatID]);

  useEffect(() => {
    void pager.load(null);
    const stop = tg.onActivated(() => void pager.load(null));
    return () => {
      stop();
      names.dispose();
    };
  }, [pager]);

  const current = pager.page.value;
  const empty = current?.entries.length === 0;
  // A refresh that empties the list unmounts the sheet; forget it so it does not reopen when entries return.
  useEffect(() => {
    if (empty) {
      setOpened(undefined);
    }
  }, [empty]);
  const firstError = pager.firstError.value;
  if (!current && firstError !== undefined) {
    return <LoadError message={firstError} onRetry={() => void pager.load(null)} />;
  }
  if (!current) {
    return (
      <>
        <PageTitle>{text.applications}</PageTitle>
        <ListSkeleton rows={firstPageRows} badge shown={skeletonShown} />
      </>
    );
  }

  const moreError = pager.moreError.value;
  const more = moreError?.cursor ?? (current.next || undefined);
  const refreshError = pager.refreshError.value;
  const fade = skeletonShown.current ? "settings-fade-in" : undefined;
  if (current.entries.length === 0 && more === undefined) {
    return (
      <>
        <PageTitle>{text.applications}</PageTitle>
        {refreshError !== undefined && <RefreshFailed onRetry={() => void pager.load(null)} disabled={pager.loading.value !== undefined} />}
        <div class={fade}>
          <FullPage icon={<ListIcon />} title={text.noApplications} message={text.noApplicationsHint(current.retention_days)} />
        </div>
      </>
    );
  }

  const days = groupByDay(current.entries, new Date(), lang);
  return (
    <>
      <div inert={opened !== undefined}>
        <PageTitle>{text.applications}</PageTitle>
        {refreshError !== undefined && <RefreshFailed onRetry={() => void pager.load(null)} disabled={pager.loading.value !== undefined} />}
        <div class={fade}>
          {days.map((day, index) => {
            const last = index === days.length - 1;
            return (
              <Section key={day.label} header={day.label} footer={last ? text.applicationsFooter(current.retention_days) : undefined}>
                {day.entries.map(entry => {
                  const status = statusLabel(entry.status, lang);
                  return (
                    <Cell
                      key={`${entry.id}-${entry.requested_at}`}
                      title={<NameTitle id={entry.id} names={names} />}
                      subtitle={applicationSubtitle(entry, lang)}
                      ellipsis
                      value={status && <span class="settings-badge" data-tone={status.tone}>{status.text}</span>}
                      onClick={(event) => {
                        opener.current = event.currentTarget;
                        setOpened(entry);
                      }}
                    />
                  );
                })}
                {last && more !== undefined && <MoreCell loading={pager.loading.value === "more"} failed={moreError !== undefined}
                  disabled={pager.loading.value !== undefined} badge onClick={() => void pager.load(more)} />}
                {last && moreError !== undefined && pager.loading.value !== "more" &&
                  <p class="settings-field-error" role="alert">{moreError.message}</p>}
              </Section>
            );
          })}
        </div>
      </div>
      {opened && (
        <ApplicantSheet key={`${opened.id}-${opened.requested_at}`} chatID={chatID} entry={opened}
          listName={names.names.value.get(opened.id)?.name} onClose={closeDetail} />
      )}
    </>
  );
}
