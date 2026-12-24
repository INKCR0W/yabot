import { language } from "../../shared/lang";
import { adActionText, adKindText, adSourceText } from "../ads";
import type { AdDetail, AdRecord } from "../ads";
import { fullName } from "../applicant";
import { dayTimeText } from "../records";
import { chatPath } from "../store";
import { settingsText } from "../text";
import { PersonSheet, ProfileSection, Row, SheetSection, useDetail } from "./person-sheet";

type AdSheetProps = {
  chatID: number;
  // As the list shows it, until the details arrive.
  entry: AdRecord;
  // Must keep its identity for the life of the sheet.
  onClose: () => void;
};

export function AdSheet({ chatID, entry, onClose }: AdSheetProps) {
  const text = settingsText();
  const lang = language();
  const { detail, retry } = useDetail<AdDetail>(chatPath(chatID, `/ads/${entry.id}`));
  const data = detail.status === "ready" ? detail.data : undefined;
  const record = data?.record ?? entry;
  const profile = data?.profile ?? undefined;
  const name = (profile && fullName(profile)) || record.name || "";
  const recordedUsernames = record.username ? [record.username] : [];

  return (
    <PersonSheet label={text.adRecordDetails} id={record.user_id} name={name}
      usernames={profile ? profile.usernames ?? [] : recordedUsernames} profile={profile}
      loading={detail.status === "loading" && !name} onClose={onClose}>
      <SheetSection header={text.message}>
        <div class="person-row person-stack">
          <div class="person-value">{record.text}</div>
        </div>
      </SheetSection>

      <SheetSection header={text.adVerdict}>
        <Row label={text.adKind}>{adKindText(record.kind, lang)}</Row>
        <Row label={text.adSource}>{adSourceText(record.source, lang)}</Row>
        <Row label={text.sentAt}>{dayTimeText(record.sent_at, new Date(), lang)}</Row>
        <Row label={text.adAction}>{adActionText(record, lang)}</Row>
      </SheetSection>

      <ProfileSection detail={detail} onRetry={retry} />
    </PersonSheet>
  );
}
