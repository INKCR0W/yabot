import type { ComponentChildren } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import { language } from "../../shared/lang";
import { tg } from "../../shared/tg";
import { avatarLetter, avatarURL, birthdateText, dcText, languageText, memberStatusText, ratingText } from "../applicant";
import type { UserProfile } from "../applicant";
import { CloseIcon, OpenIcon } from "../icons";
import { call, closeSheet } from "../store";
import { settingsText } from "../text";

// failed carries the API's message, so a refusal or a busy server is not reported as a Telegram failure.
type Detail<T> =
  | { status: "loading" }
  | { status: "failed"; message: string; isRetryable: boolean }
  | { status: "ready"; data: T };

const copyNoticeMs = 1500;

// Loads what a sheet shows. refresh keeps the loaded data on screen; retry goes back to loading.
export function useDetail<T>(path: string) {
  const [detail, setDetail] = useState<Detail<T>>({ status: "loading" });
  const [attempt, setAttempt] = useState(0);
  const lookup = useRef<AbortController | undefined>(undefined);

  useEffect(() => {
    const controller = new AbortController();
    lookup.current = controller;
    void call<T>("GET", path, undefined, { signal: controller.signal })
      .then((result) => {
        if (!controller.signal.aborted) {
          // A missing record or a lost permission does not change on retry.
          setDetail(previous => result.ok
            ? { status: "ready", data: result.data }
            : previous.status === "ready"
              ? previous
              : { status: "failed", message: result.message, isRetryable: result.status === 0 || result.status === 429 || result.status >= 500 });
        }
      });
    return () => controller.abort();
  }, [path, attempt]);

  const refresh = () => setAttempt(previous => previous + 1);
  const retry = () => {
    setDetail({ status: "loading" });
    refresh();
  };
  const abort = () => lookup.current?.abort();
  return { detail, setDetail, refresh, retry, abort };
}

export function Bar({ width }: { width: string }) {
  return <span class="settings-bar" style={{ width }} aria-hidden="true" />;
}

export function Row({ label, danger, children }: { label: ComponentChildren; danger?: boolean; children: ComponentChildren }) {
  return (
    <div class="person-row">
      <span class="person-label">{label}</span>
      <span class="person-value" data-tone={danger ? "danger" : undefined}>{children}</span>
    </div>
  );
}

export function SheetSection({ header, footer, children }: { header: ComponentChildren; footer?: string; children: ComponentChildren }) {
  return (
    <section class="person-section">
      <h3 class="settings-section-header">{header}</h3>
      <div class="settings-section-card">{children}</div>
      {footer && <p class="settings-section-footer">{footer}</p>}
    </section>
  );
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

type PersonSheetProps = {
  // Names the dialog for screen readers.
  label: string;
  id: number;
  name: string;
  usernames: readonly string[];
  profile: UserProfile | undefined;
  // Shows placeholders for the avatar, the name and the usernames.
  loading: boolean;
  // Must keep its identity for the life of the sheet.
  onClose: () => void;
  children: ComponentChildren;
};

export function PersonSheet({ label, id, name, usernames, profile, loading, onClose, children }: PersonSheetProps) {
  const text = settingsText();
  const [copyNotice, setCopyNotice] = useState("");
  const sheet = useRef<HTMLDivElement>(null);
  const copyTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);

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

  async function copyID() {
    let notice = text.copied;
    try {
      await navigator.clipboard.writeText(String(id));
    } catch {
      // The WebView may lack the Clipboard API or refuse the write.
      notice = text.copyFailed;
    }
    setCopyNotice(notice);
    clearTimeout(copyTimer.current);
    copyTimer.current = setTimeout(() => setCopyNotice(""), copyNoticeMs);
  }

  return (
    <>
      <div class="sheet-backdrop" aria-hidden="true" onClick={onClose} />
      <div class="sheet" role="dialog" aria-modal="true" aria-label={label} tabIndex={-1} ref={sheet}>
        <button type="button" class="sheet-close" aria-label={text.close} onClick={onClose}><CloseIcon /></button>
        <div class="person-head">
          {loading ? <div class="person-avatar" data-loading aria-hidden="true" /> : <Avatar name={name} username={profile?.usernames?.[0]} />}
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
              <button type="button" class="person-id" aria-label={`${text.copyUserID}: ${id}`} onClick={() => void copyID()}>
                ID: {id}
              </button>
              {profile?.dc !== undefined && <span>· DC{profile.dc}</span>}
              <span class="person-copied" role="status">{copyNotice}</span>
            </div>
          </div>
        </div>
        {children}
      </div>
    </>
  );
}

function telegramLink(username: string) {
  return `https://t.me/${username}`;
}

function ProfileRows({ profile }: { profile: UserProfile }) {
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

type ProfileSectionProps = { detail: Detail<{ profile: UserProfile | null }>; onRetry: () => void };

export function ProfileSection({ detail, onRetry }: ProfileSectionProps) {
  const text = settingsText();
  const loading = detail.status === "loading";
  const profile = detail.status === "ready" ? detail.data.profile : null;
  return (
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
            <button type="button" class="person-retry" onClick={onRetry}>{text.retry}</button>}
        </div>
      )}
    </SheetSection>
  );
}
