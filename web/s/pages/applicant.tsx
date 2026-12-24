import { useSignal } from "@preact/signals";
import type { ComponentChildren } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import { language } from "../../shared/lang";
import { tg } from "../../shared/tg";
import {
  avatarLetter, avatarURL, banFailed, birthdateText, blacklistAction, currentApplication, dcText, fullName, languageText,
  memberStatusText, ratingText, requestedText,
} from "../applicant";
import type { ApplicantDetail, ApplicantProfile, BanOutcome } from "../applicant";
import { modeText, reasonText, statusLabel } from "../applications";
import type { Application } from "../applications";
import { errorKind } from "../errors";
import { CloseIcon, OpenIcon } from "../icons";
import { fitPopupTitle } from "../popup";
import { call, chatPath, closeSheet, useNavigate } from "../store";
import { settingsText } from "../text";

// failed carries the API's message, so a refusal or a busy server is not reported as a Telegram failure.
type Detail =
  | { status: "loading" }
  | { status: "failed"; message: string; isRetryable: boolean }
  | { status: "ready"; data: ApplicantDetail };

const copyNoticeMs = 1500;
// A ban declines a running verification in the background, which usually takes less than this.
const refreshDelayMs = 1000;

function Bar({ width }: { width: string }) {
  return <span class="settings-bar" style={{ width }} aria-hidden="true" />;
}

function Row({ label, danger, children }: { label: ComponentChildren; danger?: boolean; children: ComponentChildren }) {
  return (
    <div class="person-row">
      <span class="person-label">{label}</span>
      <span class="person-value" data-tone={danger ? "danger" : undefined}>{children}</span>
    </div>
  );
}

function SheetSection({ header, footer, children }: { header: ComponentChildren; footer?: string; children: ComponentChildren }) {
  return (
    <section class="person-section">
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
    <div class="person-avatar" aria-hidden="true">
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
        <div class="person-row person-stack">
          <div class="person-label">{text.bio}</div>
          <div class="person-value">{profile.bio}</div>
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
        <button type="button" class="person-row person-open" onClick={() => tg.openTelegramLink(telegramLink(username))}>
          <OpenIcon />{text.openInTelegram}
        </button>
      )}
    </>
  );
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
  const [detail, setDetail] = useState<Detail>({ status: "loading" });
  const [attempt, setAttempt] = useState(0);
  const [blacklistNotice, setBlacklistNotice] = useState<{ message: string; isFailure: boolean }>();
  const navigate = useNavigate();
  const acting = useSignal(false);
  const changed = useRef(false);
  const closed = useRef(false);
  const [copyNotice, setCopyNotice] = useState("");
  const sheet = useRef<HTMLDivElement>(null);
  const copyTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const lookup = useRef<AbortController | undefined>(undefined);
  const refreshTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);

  useEffect(() => {
    const controller = new AbortController();
    lookup.current = controller;
    void call<ApplicantDetail>("GET", chatPath(chatID, `/applicants/${entry.id}`), undefined, { signal: controller.signal })
      .then((result) => {
        if (!controller.signal.aborted) {
          // A missing record or a lost permission does not change on retry.
          // A failed refresh after a blacklist change keeps what is shown.
          setDetail(previous => result.ok
            ? { status: "ready", data: result.data }
            : previous.status === "ready"
              ? previous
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
      clearTimeout(refreshTimer.current);
      if (closeSheet.value === onClose) {
        closeSheet.value = undefined;
      }
      closed.current = true;
      if (changed.current) {
        onChanged();
      }
    };
  }, []);

  function retry() {
    setDetail({ status: "loading" });
    setAttempt(previous => previous + 1);
  }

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
      lookup.current?.abort();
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
        refreshTimer.current = setTimeout(() => setAttempt(previous => previous + 1), refreshDelayMs);
      }
    } finally {
      acting.value = false;
    }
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
  const action = data && blacklistAction(data);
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
        <div class="person-head">
          {loading ? <div class="person-avatar" data-loading aria-hidden="true" /> : <Avatar name={name} username={usernames[0]} />}
          <div class="person-id-block">
            {loading
              ? <h2 class="person-name"><Bar width="8rem" /></h2>
              : name && (
                <h2 class="person-name">
                  {name}
                  {profile?.is_premium && <span class="person-premium" role="img" aria-label="Premium">★</span>}
                </h2>
              )}
            {loading
              ? <div class="person-username"><Bar width="5rem" /></div>
              : usernames.length > 0 && (
                <div class="person-username">
                  {usernames.map((username, index) => (
                    <span key={username}>{index > 0 && <span class="person-separator"> · </span>}@{username}</span>
                  ))}
                </div>
              )}
            <div class="person-idline">
              <button type="button" class="person-id" aria-label={`${text.copyUserID}: ${entry.id}`} onClick={() => void copyID()}>
                ID: {entry.id}
              </button>
              {profile?.dc !== undefined && <span>· DC{profile.dc}</span>}
              <span class="person-copied" role="status">{copyNotice}</span>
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
            <div class="person-row">
              <span class="person-failed">{detail.status === "failed" ? detail.message : text.profileFailed}</span>
              {(detail.status !== "failed" || detail.isRetryable) &&
                <button type="button" class="person-retry" onClick={retry}>{text.retry}</button>}
            </div>
          )}
        </SheetSection>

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
          <Row label={text.requested}>{requestedText(shown.requested_at, now, lang)}</Row>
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
                    {requestedText(application.requested_at, now, lang)}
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
      </div>
    </>
  );
}
