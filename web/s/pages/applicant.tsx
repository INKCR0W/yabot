import { language } from "../../shared/lang";
import { banFailed, blacklistAction, currentApplication, fullName } from "../applicant";
import type { ApplicantDetail, BanOutcome } from "../applicant";
import { modeText, reasonText, statusLabel } from "../applications";
import type { Application } from "../applications";
import { fitPopupTitle } from "../popup";
import { dayTimeText } from "../records";
import { chatPath } from "../store";
import { settingsText } from "../text";
import { Bar, PersonSheet, ProfileSection, Row, SheetSection, useDetail } from "./person-sheet";
import { SheetActions, useSheetActions } from "./sheet-actions";

function StatusBadge({ status }: { status: string }) {
  const label = statusLabel(status, language());
  return label ? <span class="settings-badge" data-tone={label.tone}>{label.text}</span> : null;
}

type ApplicantSheetProps = {
  chatID: number;
  canEditSettings: boolean;
  entry: Application;
  // The name the list already shows, used when the profile has no name.
  listName?: string;
  // Must keep its identity for the life of the sheet.
  onClose: () => void;
  // Called once the sheet is closed, if it changed the blacklist.
  onChanged: () => void;
};

export function ApplicantSheet({ chatID, canEditSettings, entry, listName, onClose, onChanged }: ApplicantSheetProps) {
  const text = settingsText();
  const lang = language();
  const now = new Date();
  const details = useDetail<ApplicantDetail>(chatPath(chatID, `/applicants/${entry.id}`));
  const { act, isActing, notice } = useSheetActions(chatID, details, onChanged);
  const { detail } = details;
  const loading = detail.status === "loading";
  const data = detail.status === "ready" ? detail.data : undefined;
  const profile = data?.profile ?? undefined;
  const action = data && blacklistAction(data);
  const name = (profile && fullName(profile)) || listName || "";
  const current = data ? currentApplication(entry, data.applications) : -1;
  const shown = (current >= 0 && data?.applications[current]) || entry;
  const reason = reasonText(shown, lang);

  const ban = () => act<{ outcome: BanOutcome }>({
    popup: {
      title: fitPopupTitle(text.banTitle, name || String(entry.id)), message: text.banMessage, confirmText: text.ban, cancelText: text.cancel,
      destructive: true,
    },
    method: "POST",
    path: `/applicants/${entry.id}/ban`,
    done: ({ outcome }) => ({
      notice: { message: text.banOutcomes[outcome], isFailure: banFailed(outcome) },
      change: outcome === "target_admin" ? undefined : { blacklisted: true },
    }),
  });
  const unban = () => act({
    method: "DELETE",
    path: `/blacklist/${entry.id}`,
    done: () => ({ notice: { message: text.unbanned, isFailure: false }, change: { blacklisted: false } }),
  });
  const actions = action === "ban" ? [{ label: text.ban, danger: true, onClick: ban }]
    : action === "remove" ? [{ label: text.unban, onClick: unban }]
      : [];

  return (
    <PersonSheet label={text.applicantDetails} id={entry.id} name={name} usernames={profile?.usernames ?? []} profile={profile}
      loading={loading} onClose={onClose}>
      <ProfileSection detail={detail} onRetry={details.retry} />

      {data && <SheetActions actions={actions} disabled={isActing} notice={notice} />}

      <SheetSection header={text.thisRequest}>
        {(statusLabel(shown.status, lang) || reason) && (
          <Row label={text.result}>
            <StatusBadge status={shown.status} />
            {reason && <span class="person-note">{reason}</span>}
          </Row>
        )}
        <Row label={text.requested}>{dayTimeText(shown.requested_at, now, lang)}</Row>
        <Row label={text.verifiedIn}>{modeText(shown.mode, lang)}</Row>
      </SheetSection>

      {loading && (
        <SheetSection header={<Bar width="8rem" />}>
          {[0, 1].map(index => (
            <div class="person-row" key={index} aria-hidden="true">
              <span class="person-label"><Bar width="6rem" /></span>
              <span class="person-value"><span class="settings-bar settings-bar-pill" /></span>
            </div>
          ))}
        </SheetSection>
      )}
      {data && (
        <SheetSection header={text.applicantHistory(data.applications.length)} footer={text.applicationsFooter(data.retention_days, canEditSettings)}>
          {data.applications.map((application, index) => {
            const note = reasonText(application, lang);
            return (
              <Row key={index} label={
                <>
                  {dayTimeText(application.requested_at, now, lang)}
                  {index === current && <span class="person-current">{text.thisOne}</span>}
                </>
              }>
                {note && <span class="person-note">{note}</span>}
                <StatusBadge status={application.status} />
              </Row>
            );
          })}
        </SheetSection>
      )}
    </PersonSheet>
  );
}
