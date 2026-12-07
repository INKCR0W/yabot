import { useSignal } from "@preact/signals";
import { useContext, useEffect, useRef } from "preact/hooks";
import { tg } from "../../shared/tg";
import { announcementLimit, canSendAnnouncement, shouldPollAnnouncement } from "../announcements";
import { Banner, Cell, Section, Skeleton, TextArea } from "../components";
import { useMainButton } from "../main-button";
import { call, EntryContext, expired, stack } from "../store";
import { settingsText } from "../text";
import { LoadError, MaintainerDenied, PageTitle } from "./common";

type Progress = { running: boolean; total: number; sent: number; failed: number };
type Load =
  | { status: "loading" }
  | { status: "error"; message: string; forbidden: boolean }
  | { status: "ready"; progress: Progress | null };

const path = "/api/v1/maintainer/announcements";
const pollDelayMs = 3000;

function AnnouncementProgress({ progress }: { progress: Progress }) {
  const text = settingsText();
  const { running, total, sent, failed } = progress;
  return (
    <Section header={text.previousAnnouncement}>
      <Cell
        title={
          <>
            {running ? text.sending : text.sentComplete} · {sent} / {total}
            <progress
              class="settings-announcement-progress"
              aria-label={text.previousAnnouncement}
              max={total || 1}
              value={total === 0 && !running ? 1 : sent + failed}
            />
          </>
        }
        subtitle={`${text.announcementFailed} ${failed}`}
      />
    </Section>
  );
}

export function AnnouncementsPage() {
  const text = settingsText();
  const origin = useContext(EntryContext);
  const timer = useRef<number | undefined>(undefined);
  const load = useSignal<Load>({ status: "loading" });
  const awaitingProgress = useSignal(false);
  const submission = useSignal<"idle" | "confirming" | "sending">("idle");
  const announcement = useSignal("");
  const banner = useSignal("");
  const fieldError = useSignal("");

  function onTop() {
    return !expired.value && stack.value[stack.value.length - 1]?.id === origin;
  }

  function isRunning() {
    const state = load.value;
    return awaitingProgress.value || (state.status === "ready" && state.progress?.running === true);
  }

  async function refresh() {
    if (!onTop()) {
      return;
    }
    const result = await call<Progress | null>("GET", path);
    if (!onTop()) {
      return;
    }
    if (result.ok) {
      load.value = { status: "ready", progress: result.data };
      awaitingProgress.value = false;
      banner.value = "";
    } else if (result.status === 403 || load.value.status !== "ready") {
      load.value = { status: "error", message: result.message, forbidden: result.status === 403 };
      return;
    } else {
      banner.value = result.message;
    }
    if (shouldPollAnnouncement(isRunning(), onTop())) {
      timer.current = window.setTimeout(() => void refresh(), pollDelayMs);
    }
  }

  function retry() {
    load.value = { status: "loading" };
    void refresh();
  }

  useEffect(() => {
    void refresh();
    return () => window.clearTimeout(timer.current);
  }, [origin]);

  async function send() {
    const value = announcement.value;
    if (submission.value !== "idle" || !onTop() || !canSendAnnouncement(value, isRunning())) {
      return;
    }
    submission.value = "confirming";
    const confirmed = await tg.showPopup({
      title: text.sendAnnouncementTitle,
      message: text.sendAnnouncementMessage,
      cancelText: text.cancel,
      confirmText: text.send,
    });
    if (!confirmed || !onTop()) {
      submission.value = "idle";
      return;
    }
    submission.value = "sending";
    fieldError.value = "";
    banner.value = "";
    const result = await call("POST", path, { text: value });
    if (!onTop()) {
      return;
    }
    if (result.ok) {
      awaitingProgress.value = true;
      announcement.value = "";
      void refresh();
    } else if (result.status === 403) {
      load.value = { status: "error", message: result.message, forbidden: true };
    } else if (result.status === 409) {
      fieldError.value = result.message;
      awaitingProgress.value = true;
      void refresh();
    } else {
      banner.value = result.message;
    }
    submission.value = "idle";
  }

  const state = load.value;
  useMainButton(state.status === "ready" ? {
    text: text.send,
    onClick: send,
    disabled: submission.value !== "idle" || !canSendAnnouncement(announcement.value, isRunning()),
    progress: submission.value === "sending",
  } : undefined);

  if (state.status === "loading") {
    return <Skeleton rows={2} />;
  }
  if (state.status === "error") {
    return state.forbidden
      ? <MaintainerDenied message={state.message} />
      : <LoadError message={state.message} onRetry={retry} />;
  }
  return (
    <>
      {banner.value && <Banner message={banner.value} />}
      <PageTitle>{text.announcements}</PageTitle>
      {state.progress && <AnnouncementProgress progress={state.progress} />}
      <Section header={text.newAnnouncement}>
        <TextArea
          label={text.newAnnouncement}
          hideLabel
          value={announcement.value}
          placeholder={text.announcementPlaceholder}
          maxLength={announcementLimit}
          disabled={submission.value !== "idle"}
          error={fieldError.value}
          onChange={value => {
            announcement.value = value;
            fieldError.value = "";
          }}
        />
      </Section>
    </>
  );
}
