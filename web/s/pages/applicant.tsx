import type { ComponentChildren } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import { language } from "../../shared/lang";
import { tg } from "../../shared/tg";
import {
  avatarLetter, avatarURL, birthdateText, currentApplication, dcText, fullName, languageText, memberStatusText, ratingText,
  requestedText,
} from "../applicant";
import type { ApplicantDetail, ApplicantProfile } from "../applicant";
import { modeText, reasonText, statusLabel } from "../applications";
import type { Application } from "../applications";
import { CloseIcon, OpenIcon } from "../icons";
import { call, chatPath, closeSheet } from "../store";
import { settingsText } from "../text";

// failed carries the API's message, so a refusal or a busy server is not reported as a Telegram failure.
type Detail =
  | { status: "loading" }
  | { status: "failed"; message: string; isRetryable: boolean }
  | { status: "ready"; data: ApplicantDetail };

const copyNoticeMs = 1500;

function Bar({ width }: { width: string }) {
  return <span class="settings-bar" style={{ width }} aria-hidden="true" />;
}

function Row({ label, danger, children }: { label: ComponentChildren; danger?: boolean; children: ComponentChildren }) {
  return (
    <div class="ad-row">
      <span class="ad-label">{label}</span>
      <span class="ad-value" data-tone={danger ? "danger" : undefined}>{children}</span>
    </div>
  );
}

function SheetSection({ header, footer, children }: { header: ComponentChildren; footer?: string; children: ComponentChildren }) {
  return (
    <section class="ad-section">
      <h3 class="settings-section-header">{header}</h3>
      <div class="settings-section-card">{children}</div>
      {footer && <p class="settings-section-footer">{footer}</p>}
    </section>
  );
}

function StatusBadge({ status }: { status: string }) {
  const label = statusLabel(status, language());
  return label ? <span class="settings-badge" data-tone={label.tone}>{label.text}</span> : null;
}

function Avatar({ name, username }: { name: string; username?: string }) {
  const [broken, setBroken] = useState(false);
  return (
    <div class="ad-avatar" aria-hidden="true">
      {username && !broken
        // Telegram may answer with a 1x1 image instead of a photo.
        ? <img src={avatarURL(username)} alt="" referrerpolicy="no-referrer" onError={() => setBroken(true)}
          onLoad={(event) => setBroken(event.currentTarget.naturalWidth <= 1)} />
        : avatarLetter(name)}
    </div>
  );
}

function telegramLink(username: string) {
  return `https://t.me/${username}`;
}

function ProfileRows({ profile }: { profile: ApplicantProfile }) {
  const text = settingsText();
  const lang = language();
  const now = new Date();
  const status = memberStatusText(profile, now, lang);
  const channel = profile.personal_chat;
  const username = profile.usernames?.[0];
  return (
    <>
      {status && <Row label={text.inThisGroup} danger={status.danger}>{status.text}</Row>}
      {profile.bio && (
        <div class="ad-row ad-stack">
          <div class="ad-label">{text.bio}</div>
          <div class="ad-value">{profile.bio}</div>
        </div>
      )}
      {profile.birthdate && <Row label={text.birthday}>{birthdateText(profile.birthdate, lang)}</Row>}
      {channel && (
        <Row label={text.personalChannel}>
          {channel.username
            ? <a href={telegramLink(channel.username)} onClick={(event) => {
              event.preventDefault();
              tg.openTelegramLink(telegramLink(channel.username!));
            }}>{channel.title}</a>
            : channel.title}
        </Row>
      )}
      {profile.rating !== undefined && (
        // Telegram documents a negative Star rating level as likely a reason for concern.
        <Row label={text.rating} danger={profile.rating < 0}>{ratingText(profile.rating, lang)}</Row>
      )}
      {profile.language && <Row label={text.clientLanguage}>{languageText(profile.language, lang)}</Row>}
      {profile.dc !== undefined && <Row label={text.dataCenter}>{dcText(profile.dc, lang)}</Row>}
      {username && (
        <button type="button" class="ad-row ad-open" onClick={() => tg.openTelegramLink(telegramLink(username))}>
          <OpenIcon />{text.openInTelegram}
        </button>
      )}
    </>
  );
}

type ApplicantSheetProps = {
  chatID: number;
  entry: Application;
  // The name the list already shows, used when the profile has no name.
  listName?: string;
  // Must keep its identity for the life of the sheet.
  onClose: () => void;
};

export function ApplicantSheet({ chatID, entry, listName, onClose }: ApplicantSheetProps) {
  const text = settingsText();
  const lang = language();
  const now = new Date();
  const [detail, setDetail] = useState<Detail>({ status: "loading" });
  const [attempt, setAttempt] = useState(0);
  const [copyNotice, setCopyNotice] = useState("");
  const sheet = useRef<HTMLDivElement>(null);
  const copyTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);

  useEffect(() => {
    const controller = new AbortController();
    void call<ApplicantDetail>("GET", chatPath(chatID, `/applicants/${entry.id}`), undefined, undefined, controller.signal)
      .then((result) => {
        if (!controller.signal.aborted) {
          // A missing record or a lost permission does not change on retry.
          setDetail(result.ok
            ? { status: "ready", data: result.data }
            : { status: "failed", message: result.message, isRetryable: result.status === 0 || result.status === 429 || result.status >= 500 });
        }
      });
    return () => controller.abort();
  }, [chatID, entry.id, attempt]);

  useEffect(() => {
    sheet.current?.focus({ preventScroll: true });
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        onClose();
      }
    };
    document.addEventListener("keydown", onKeyDown);
    closeSheet.value = onClose;
    return () => {
      document.removeEventListener("keydown", onKeyDown);
      clearTimeout(copyTimer.current);
      if (closeSheet.value === onClose) {
        closeSheet.value = undefined;
      }
    };
  }, []);

  function retry() {
    setDetail({ status: "loading" });
    setAttempt(attempt + 1);
  }

  async function copyID() {
    let notice = text.copied;
    try {
      await navigator.clipboard.writeText(String(entry.id));
    } catch {
      // The WebView may lack the Clipboard API or refuse the write.
      notice = text.copyFailed;
    }
    setCopyNotice(notice);
    clearTimeout(copyTimer.current);
    copyTimer.current = setTimeout(() => setCopyNotice(""), copyNoticeMs);
  }

  const loading = detail.status === "loading";
  const data = detail.status === "ready" ? detail.data : undefined;
  const profile = data?.profile ?? undefined;
  const name = (profile && fullName(profile)) || listName || "";
  const usernames = profile?.usernames ?? [];
  const current = data ? currentApplication(entry, data.applications) : -1;
  const shown = (current >= 0 && data?.applications[current]) || entry;
  const reason = reasonText(shown, lang);

  return (
    <>
      <div class="sheet-backdrop" aria-hidden="true" onClick={onClose} />
      <div class="sheet" role="dialog" aria-modal="true" aria-label={text.applicantDetails} tabIndex={-1} ref={sheet}>
        <button type="button" class="sheet-close" aria-label={text.close} onClick={onClose}><CloseIcon /></button>
        <div class="ad-head">
          {loading ? <div class="ad-avatar" data-loading aria-hidden="true" /> : <Avatar name={name} username={usernames[0]} />}
          <div class="ad-id-block">
            {loading
              ? <h2 class="ad-name"><Bar width="8rem" /></h2>
              : name && (
                <h2 class="ad-name">
                  {name}
                  {profile?.is_premium && <span class="ad-premium" role="img" aria-label="Premium">★</span>}
                </h2>
              )}
            {loading
              ? <div class="ad-username"><Bar width="5rem" /></div>
              : usernames.length > 0 && (
                <div class="ad-username">
                  {usernames.map((username, index) => (
                    <span key={username}>{index > 0 && <span class="ad-separator"> · </span>}@{username}</span>
                  ))}
                </div>
              )}
            <div class="ad-idline">
              <button type="button" class="ad-id" aria-label={`${text.copyUserID}: ${entry.id}`} onClick={() => void copyID()}>
                ID: {entry.id}
              </button>
              {profile?.dc !== undefined && <span>· DC{profile.dc}</span>}
              <span class="ad-copied" role="status">{copyNotice}</span>
            </div>
          </div>
        </div>

        <SheetSection header={text.telegramProfile}>
          {loading && (
            <div role="status" aria-label={text.loading}>
              {[text.inThisGroup, text.bio, text.dataCenter].map(label => <Row key={label} label={label}><Bar width="5rem" /></Row>)}
            </div>
          )}
          {!loading && profile && <ProfileRows profile={profile} />}
          {!loading && !profile && (
            <div class="ad-row">
              <span class="ad-failed">{detail.status === "failed" ? detail.message : text.profileFailed}</span>
              {(detail.status !== "failed" || detail.isRetryable) &&
                <button type="button" class="ad-retry" onClick={retry}>{text.retry}</button>}
            </div>
          )}
        </SheetSection>

        <SheetSection header={text.thisRequest}>
          {(statusLabel(shown.status, lang) || reason) && (
            <Row label={text.result}>
              <StatusBadge status={shown.status} />
              {reason && <span class="ad-note">{reason}</span>}
            </Row>
          )}
          <Row label={text.requested}>{requestedText(shown.requested_at, now, lang)}</Row>
          <Row label={text.verifiedIn}>{modeText(shown.mode, lang)}</Row>
        </SheetSection>

        {loading && (
          <SheetSection header={<Bar width="8rem" />}>
            {[0, 1].map(index => (
              <div class="ad-row" key={index} aria-hidden="true">
                <span class="ad-label"><Bar width="6rem" /></span>
                <span class="ad-value"><span class="settings-bar settings-bar-pill" /></span>
              </div>
            ))}
          </SheetSection>
        )}
        {data && (
          <SheetSection header={text.applicantHistory(data.applications.length)} footer={text.applicationsFooter(data.retention_days)}>
            {data.applications.map((application, index) => {
              const note = reasonText(application, lang);
              return (
                <Row key={index} label={
                  <>
                    {requestedText(application.requested_at, now, lang)}
                    {index === current && <span class="ad-current">{text.thisOne}</span>}
                  </>
                }>
                  {note && <span class="ad-note">{note}</span>}
                  <StatusBadge status={application.status} />
                </Row>
              );
            })}
          </SheetSection>
        )}
      </div>
    </>
  );
}
