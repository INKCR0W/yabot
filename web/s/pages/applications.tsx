import { useEffect, useMemo } from "preact/hooks";
import { language } from "../../shared/lang";
import { applicationFilters, applicationsQuery, applicationSubtitle, groupByDay, statusLabel } from "../applications";
import type { Application, ApplicationFilter } from "../applications";
import { NameTitle } from "../components/loading";
import { createNames, namesPath } from "../names";
import type { NamesResponse } from "../names";
import { peerTitle } from "../peer-list";
import { call, chatPath } from "../store";
import { settingsText } from "../text";
import { ApplicantSheet } from "./applicant";
import { RecordsPage } from "./records";

type ApplicationsPageProps = { chatID: number; canEditSettings: boolean; initialFilter: ApplicationFilter | undefined };

const entryKey = (entry: Application) => `${entry.id}-${entry.requested_at}`;

export function ApplicationsPage({ chatID, canEditSettings, initialFilter = "all" }: ApplicationsPageProps) {
  const text = settingsText();
  const lang = language();
  const names = useMemo(() => createNames((ids, signal) =>
    call<NamesResponse>("GET", namesPath(chatPath(chatID, "/names"), ids), undefined, { signal })), [chatID]);
  useEffect(() => names.dispose, [names]);

  return (
    <RecordsPage<Application, ApplicationFilter>
      chatID={chatID}
      title={text.applications}
      filters={applicationFilters}
      filterLabels={text.applicationFilters}
      initialFilter={initialFilter}
      path={(filter, search, before) => `/applications${applicationsQuery(filter, search, before)}`}
      list={{
        groupByDay,
        row: entry => ({
          key: entryKey(entry),
          title: entry.name
            ? peerTitle({ id: entry.id, name: entry.name, username: entry.username ?? "" })
            : <NameTitle id={entry.id} names={names} />,
          subtitle: applicationSubtitle(entry, lang),
          badge: statusLabel(entry.status, lang),
        }),
        ellipsis: true,
        footer: days => text.applicationsFooter(days, canEditSettings),
        emptyTitle: text.noApplications,
        emptyHint: text.noApplicationsHint,
      }}
      sheet={(opened, close, reload) => (
        <ApplicantSheet key={entryKey(opened)} chatID={chatID} canEditSettings={canEditSettings} entry={opened}
          listName={opened.name || names.names.value.get(opened.id)?.name} onClose={close} onChanged={reload} />
      )}
    />
  );
}
