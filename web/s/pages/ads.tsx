import { language } from "../../shared/lang";
import { adBadge, adFilters, adsQuery, adSubtitle, groupAdsByDay } from "../ads";
import type { AdFilter, AdRecord } from "../ads";
import { settingsText } from "../text";
import { AdSheet } from "./ad";
import { RecordsPage } from "./records";

export function AdsPage({ chatID }: { chatID: number }) {
  const text = settingsText();
  const lang = language();
  return (
    <RecordsPage<AdRecord, AdFilter>
      chatID={chatID}
      title={text.adRecords}
      filters={adFilters}
      filterLabels={text.adFilters}
      initialFilter="all"
      path={(filter, search, before) => `/ads${adsQuery(filter, search, before)}`}
      list={{
        groupByDay: groupAdsByDay,
        row: record => ({
          key: record.id,
          title: record.name || <span class="settings-name-id">{record.user_id}</span>,
          subtitle: adSubtitle(record, lang),
          badge: adBadge(record, lang),
        }),
        ellipsis: "all",
        footer: text.adRecordsFooter,
        emptyTitle: text.noAdRecords,
        emptyHint: text.noAdRecordsHint,
      }}
      sheet={(opened, close, reload) => <AdSheet key={opened.id} chatID={chatID} entry={opened} onClose={close} onChanged={reload} />}
    />
  );
}
