import { useSignal } from "@preact/signals";
import { useEffect, useRef, useState } from "preact/hooks";
import { language } from "../../shared/lang";
import { tg } from "../../shared/tg";
import { banFailed, blacklistAction, currentApplication, fullName } from "../applicant";
import type { ApplicantDetail, BanOutcome } from "../applicant";
import { modeText, reasonText, statusLabel } from "../applications";
import type { Application } from "../applications";
import { errorKind } from "../errors";
import { fitPopupTitle } from "../popup";
import { dayTimeText } from "../records";
import { call, chatPath, useNavigate } from "../store";
import { settingsText } from "../text";
import { Bar, PersonSheet, ProfileSection, Row, SheetSection, useDetail } from "./person-sheet";

// A ban declines a running verification in the background, which usually takes less than this.
const refreshDelayMs = 1000;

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
  const { detail, setDetail, refresh, retry, abort } = useDetail<ApplicantDetail>(chatPath(chatID, `/applicants/${entry.id}`));
  const [blacklistNotice, setBlacklistNotice] = useState<{ message: string; isFailure: boolean }>();
  const navigate = useNavigate();
  const acting = useSignal(false);
  const changed = useRef(false);
  const closed = useRef(false);
  const refreshTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);

  useEffect(() => () => {
    clearTimeout(refreshTimer.current);
    closed.current = true;
    if (changed.current) {
      onChanged();
    }
  }, []);

  async function changeBlacklist(action: "ban" | "remove") {
    if (acting.value) {
      return;
    }
    acting.value = true;
    try {
      if (action === "ban" && !(await tg.showPopup({
        title: fitPopupTitle(text.banTitle, name || String(entry.id)),
        message: text.banMessage,
        confirmText: text.ban,
        cancelText: text.cancel,
        destructive: true,
      }))) {
        return;
      }
      if (closed.current) {
        return;
      }
      setBlacklistNotice(undefined);
      // A refresh still running would bring back the state before this change.
      clearTimeout(refreshTimer.current);
      abort();
      const result = action === "ban"
        ? await call<{ outcome: BanOutcome }>("POST", chatPath(chatID, `/applicants/${entry.id}/ban`))
        : await call<{ outcome?: undefined }>("DELETE", chatPath(chatID, `/blacklist/${entry.id}`));
      const written = result.ok && result.data.outcome !== "target_admin";
      if (closed.current) {
        if (written) {
          onChanged();
        }
        return;
      }
      if (!result.ok) {
        if (errorKind(result) === "forbidden") {
          navigate({ type: "claim", chatID });
        } else {
          setBlacklistNotice({ message: result.code === "limit_reached" ? text.blacklistFull : result.message, isFailure: true });
        }
        return;
      }
      const { outcome } = result.data;
      setBlacklistNotice(outcome === undefined
        ? { message: text.unbanned, isFailure: false }
        : { message: text.banOutcomes[outcome], isFailure: banFailed(outcome) });
      if (written) {
        changed.current = true;
        setDetail(previous => previous.status === "ready"
          ? { status: "ready", data: { ...previous.data, blacklisted: action === "ban" } }
          : previous);
        refreshTimer.current = setTimeout(refresh, refreshDelayMs);
      }
    } finally {
      acting.value = false;
    }
  }

  const loading = detail.status === "loading";
  const data = detail.status === "ready" ? detail.data : undefined;
  const profile = data?.profile ?? undefined;
  const action = data && blacklistAction(data);
  const name = (profile && fullName(profile)) || listName || "";
  const current = data ? currentApplication(entry, data.applications) : -1;
  const shown = (current >= 0 && data?.applications[current]) || entry;
  const reason = reasonText(shown, lang);

  return (
    <PersonSheet label={text.applicantDetails} id={entry.id} name={name} usernames={profile?.usernames ?? []} profile={profile}
      loading={loading} onClose={onClose}>
      <ProfileSection detail={detail} onRetry={retry} />

      {data && (action || blacklistNotice) && (
        <div class="person-section">
          {action && (
            <div class="settings-section-card">
              <button type="button" class="person-action" data-tone={action === "ban" ? "danger" : "link"} disabled={acting.value}
                onClick={() => void changeBlacklist(action)}>
                {action === "ban" ? text.ban : text.unban}
              </button>
            </div>
          )}
          {blacklistNotice && (
            <p class="settings-section-footer" data-tone={blacklistNotice.isFailure ? "danger" : undefined}
              role={blacklistNotice.isFailure ? "alert" : "status"}>
              {blacklistNotice.message}
            </p>
          )}
        </div>
      )}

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
