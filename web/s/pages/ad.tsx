import { language } from "../../shared/lang";
import { adActions, adActionText, adBadge, adContentText, adKindText, adPartText, adPreview, adSourceText } from "../ads";
import type { AdAction, AdDetail, AdRecord } from "../ads";
import { banFailed, fullName } from "../applicant";
import type { BanOutcome } from "../applicant";
import { fitPopupTitle } from "../popup";
import { dayTimeText } from "../records";
import { chatPath } from "../store";
import { settingsText } from "../text";
import { PersonSheet, ProfileSection, Row, SheetSection, useDetail } from "./person-sheet";
import { SheetActions, useSheetActions } from "./sheet-actions";
import type { Notice } from "./sheet-actions";

type AdSheetProps = {
  chatID: number;
  // As the list shows it, until the details arrive.
  entry: AdRecord;
  // Must keep its identity for the life of the sheet.
  onClose: () => void;
  // Called once the sheet is closed, if it changed the record.
  onChanged: () => void;
};

export function AdSheet({ chatID, entry, onClose, onChanged }: AdSheetProps) {
  const text = settingsText();
  const lang = language();
  const now = new Date();
  const details = useDetail<AdDetail>(chatPath(chatID, `/ads/${entry.id}`));
  const { act, isActing, notice } = useSheetActions(chatID, details, onChanged);
  const { detail } = details;
  const data = detail.status === "ready" ? detail.data : undefined;
  const record = data?.record ?? entry;
  const profile = data?.profile ?? undefined;
  const name = (profile && fullName(profile)) || record.name || "";
  const recordedUsernames = record.username ? [record.username] : [];

  const blacklisted = data?.blacklisted ?? false;
  const actions = adActions({ record, blacklisted }, now);
  const deletes = actions.includes("delete");
  const popups = {
    ban: { title: fitPopupTitle(text.banTitle, name || String(record.user_id)), message: deletes ? text.adBanMessage : text.banMessage, confirmText: text.ban },
    delete: { title: text.deleteMessageTitle, message: text.deleteMessageMessage, confirmText: text.delete },
    dismiss: undefined,
  };
  const labels: Record<AdAction, string> = {
    ban: deletes ? text.deleteAndBan : text.ban,
    delete: actions.includes("ban") ? text.deleteOnly : text.deleteMessage,
    dismiss: blacklisted ? text.notAnAdUnban : text.notAnAd,
  };
  const noticeOf = (action: AdAction, { message }: AdRecord, outcome?: BanOutcome): Notice => {
    if (action === "dismiss") {
      return { message: blacklisted ? text.adDismissedUnbanned : text.adDismissed, isFailure: false };
    }
    if (outcome && (banFailed(outcome) || !deletes || message === "deleted")) {
      return { message: text.banOutcomes[outcome], isFailure: banFailed(outcome) };
    }
    return message === "deleted" ? { message: text.messageDeleted, isFailure: false } : { message: text.messageNotDeleted, isFailure: true };
  };
  const run = (action: AdAction) => act<{ record: AdRecord; outcome?: BanOutcome }>({
    popup: popups[action] && { ...popups[action], cancelText: text.cancel, destructive: true },
    method: "POST",
    path: `/ads/${record.id}/${action}`,
    done: ({ record: changed, outcome }) => ({
      notice: noticeOf(action, changed, outcome),
      change: outcome === "target_admin" ? undefined
        // The refresh brings the new handler.
        : { record: changed, handler: null, blacklisted: action === "delete" ? blacklisted : action === "ban" },
    }),
  });

  return (
    <PersonSheet label={text.adRecordDetails} id={record.user_id} name={name}
      usernames={profile ? profile.usernames ?? [] : recordedUsernames} profile={profile}
      loading={detail.status === "loading" && !name} onClose={onClose}>
      <SheetSection header={adContentText(record.content, lang)}>
        <div class="person-row person-stack">
          <div class="person-value">{record.text}</div>
        </div>
      </SheetSection>

      <SheetSection header={text.adVerdict}>
        <Row label={text.adKind}>{adKindText(record.kind, lang)}</Row>
        <Row label={text.adPart}>{record.part === "text" ? adContentText(record.content, lang) : adPartText(record.part, lang)}</Row>
        <Row label={text.adSource}>{adSourceText(record.source, lang)}</Row>
        <Row label={text.sentAt}>{dayTimeText(record.sent_at, now, lang)}</Row>
        <Row label={text.adAction}>{adActionText(record, lang)}</Row>
        {data?.handler && <Row label={text.handledBy}>{data.handler.name || data.handler.id}</Row>}
      </SheetSection>

      {data && (
        <SheetActions disabled={isActing} notice={notice}
          actions={actions.map(action => ({ label: labels[action], danger: action !== "dismiss", onClick: () => run(action) }))}
          hint={record.dismissed ? undefined : record.message === "deleted" ? text.deletedForGood : blacklisted ? undefined : text.notAnAdHint} />
      )}

      <ProfileSection detail={detail} onRetry={details.retry} />

      {data && data.others.length > 0 && (
        <SheetSection header={text.otherAdRecords}>
          {data.others.map(other => {
            const badge = adBadge(other, lang);
            return (
              <div class="person-row" key={other.id}>
                <div class="person-record">
                  <div>{dayTimeText(other.sent_at, now, lang)}</div>
                  <div class="person-note settings-ellipsis">{adPreview(other, lang)}</div>
                </div>
                <span class="settings-badge" data-tone={badge.tone}>{badge.text}</span>
              </div>
            );
          })}
        </SheetSection>
      )}
    </PersonSheet>
  );
}
