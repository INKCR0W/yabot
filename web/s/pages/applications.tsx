import { useSignal } from "@preact/signals";
import { useContext, useEffect } from "preact/hooks";
import { language } from "../../shared/lang";
import { applicationRow, groupByDay, mergePage, moreApplications, statusLabel } from "../applications";
import type { ApplicationLoadFailure, ApplicationPage } from "../applications";
import { Cell, FullPage, Section, Skeleton } from "../components";
import { errorKind } from "../errors";
import { ListIcon } from "../icons";
import { call, chatPath, EntryContext, isTop, useNavigate } from "../store";
import { settingsText } from "../text";
import { LoadError, PageTitle } from "./common";

export function ApplicationsPage({ chatID }: { chatID: number }) {
  const text = settingsText();
  const lang = language();
  const origin = useContext(EntryContext);
  const navigate = useNavigate();
  const page = useSignal<ApplicationPage | undefined>(undefined);
  const loading = useSignal(false);
  const loadError = useSignal<ApplicationLoadFailure | undefined>(undefined);

  async function load(before: string | null) {
    if (loading.value || !isTop(origin)) {
      return;
    }
    loading.value = true;
    loadError.value = undefined;
    const query = before === null ? "" : `?before=${encodeURIComponent(before)}`;
    const result = await call<ApplicationPage>("GET", chatPath(chatID, `/applications${query}`));
    loading.value = false;
    if (!isTop(origin)) {
      return;
    }
    if (result.ok) {
      page.value = mergePage(page.value, result.data, before);
    } else if (errorKind(result) === "forbidden") {
      navigate({ type: "claim", chatID });
    } else if (result.status !== 401) {
      loadError.value = { message: result.message, before };
    }
  }

  useEffect(() => {
    void load(null);
  }, [chatID]);

  const failure = loadError.value;
  const current = page.value;
  if (!current) {
    return failure === undefined
      ? <Skeleton />
      : <LoadError message={failure.message} onRetry={() => void load(failure.before)} />;
  }
  const more = moreApplications(current.next, failure);
  if (current.entries.length === 0 && more === undefined) {
    return <FullPage icon={<ListIcon />} title={text.noApplications} message={text.noApplicationsHint(current.retention_days)} />;
  }

  const days = groupByDay(current.entries, new Date(), lang);
  return (
    <>
      <PageTitle>{text.applications}</PageTitle>
      {days.map((day, index) => {
        const last = index === days.length - 1;
        return (
          <Section key={day.label} header={day.label} footer={last ? text.applicationsFooter(current.retention_days) : undefined}>
            {day.entries.map(entry => {
              const status = statusLabel(entry.status, lang);
              return (
                <Cell
                  key={`${entry.id}-${entry.requested_at}`}
                  {...applicationRow(entry, lang)}
                  ellipsis
                  value={status && <span class="settings-badge" data-tone={status.tone}>{status.text}</span>}
                />
              );
            })}
            {last && more !== undefined && <Cell class="settings-peer-more" title={failure === undefined ? text.loadMore : text.retry}
              tone="link" disabled={loading.value} onClick={() => void load(more)} />}
            {last && failure !== undefined && <p class="settings-field-error" role="alert">{failure.message}</p>}
          </Section>
        );
      })}
    </>
  );
}
