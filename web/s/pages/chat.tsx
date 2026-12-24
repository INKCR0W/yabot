import { signal, useSignal } from "@preact/signals";
import { useEffect, useRef } from "preact/hooks";
import type { APIResult } from "../../shared/api";
import { tg } from "../../shared/tg";
import { Cell, Section } from "../components";
import { errorKind } from "../errors";
import { initialForm } from "../patch";
import type { RenderedSpec, SettingsResponse } from "../schema/types";
import { formatCount } from "../stats";
import { call, chatPath, useDelay, useLoad, useNavigate } from "../store";
import { settingsText } from "../text";
import { LoadError } from "./common";

type Summary = { feature: string; title: string; lines: string[] };
type ChatDetail = {
  id: number;
  title: string;
  state: "active" | "degraded";
  guard_assigned: boolean;
  blocked_total: number;
  blocked_today: number;
  verifying: number;
  // Missing when the server does not check for ads.
  ads_today?: number;
  role: "owner" | "manager";
  summaries: Summary[];
};
// settings is missing for a manager, who may not read them.
type Loaded = { detail: ChatDetail; settings?: SettingsResponse };

function Badge({ ok, children }: { ok: boolean; children: string }) {
  return <span class="settings-badge" data-tone={ok ? "ok" : "warn"}>{children}</span>;
}

// The settings answer 403 to every manager, so only the detail tells whether the user lost access.
export function combineChat(detail: APIResult<ChatDetail>, settings: APIResult<SettingsResponse>): APIResult<Loaded> {
  if (!detail.ok) {
    return detail;
  }
  if (detail.data.role === "manager") {
    return { ok: true, status: 200, data: { detail: detail.data } };
  }
  return settings.ok ? { ok: true, status: 200, data: { detail: detail.data, settings: settings.data } } : settings;
}

const checkingDelayMs = 500;
// Shown with the group itself, not with what the bot does in it.
const accessFeature = "access";

// The detail request waits for Telegram to confirm the group, so a slow load says why.
function ChatLoading() {
  const text = settingsText();
  const slow = useDelay(checkingDelayMs);
  return (
    <div class="settings-loading" role="status">
      <span class="settings-spinner" aria-hidden="true" />
      <p class="settings-loading-text">{slow.value ? text.checkingChat : text.loading}</p>
    </div>
  );
}

export function ChatPage({ chatID }: { chatID: number }) {
  const text = settingsText();
  const navigate = useNavigate();
  const purging = useSignal(false);
  const purgeError = useSignal("");
  const members = useSignal<number | undefined>(undefined);
  const memberRequest = useRef<AbortController | undefined>(undefined);

  async function loadMembers() {
    memberRequest.current?.abort();
    const controller = new AbortController();
    memberRequest.current = controller;
    const result = await call<{ count: number }>("GET", chatPath(chatID, "/members"), undefined, { signal: controller.signal });
    if (!controller.signal.aborted) {
      members.value = result.ok ? result.data.count : undefined;
    }
  }

  const { load, reload, refresh } = useLoad<Loaded>(
    async () => {
      void loadMembers();
      return combineChat(...await Promise.all([
        call<ChatDetail>("GET", chatPath(chatID)),
        call<SettingsResponse>("GET", chatPath(chatID, "/settings")),
      ]));
    },
    chatID,
    failure => {
      if (errorKind(failure) !== "forbidden") {
        return false;
      }
      navigate({ type: "claim", chatID });
      return true;
    },
  );

  // The owner may have changed the bot setup in Telegram meanwhile; the old content stays until the new one arrives.
  useEffect(() => {
    const unsubscribe = tg.onActivated(() => void refresh());
    return () => {
      unsubscribe();
      memberRequest.current?.abort();
    };
  }, [chatID]);

  async function purge(title: string) {
    const confirmed = await tg.showPopup({
      title: text.purgeTitle,
      message: text.purgeMessage,
      confirmText: text.delete,
      cancelText: text.cancel,
    });
    if (!confirmed || purging.value) {
      return;
    }
    purging.value = true;
    purgeError.value = "";
    const result = await call("POST", chatPath(chatID, "/purge"), { confirm: title });
    purging.value = false;
    if (result.ok) {
      navigate({ type: "finish", page: { kind: "purged" } });
    } else if (errorKind(result) === "forbidden") {
      navigate({ type: "claim", chatID });
    } else {
      purgeError.value = result.message;
    }
  }

  const state = load.value;
  if (state.status === "loading") {
    return <ChatLoading />;
  }
  if (state.status === "error") {
    return <LoadError message={state.message} onRetry={() => {
      members.value = undefined;
      void reload();
    }} />;
  }

  const { detail, settings } = state.data;
  const rightsOK = detail.state === "active";
  const access = settings?.specs.find(spec => spec.feature === accessFeature);
  const features = settings?.specs.filter(spec => spec.feature !== accessFeature) ?? [];

  function settingsCell(spec: RenderedSpec) {
    const lines = detail.summaries.find(summary => summary.feature === spec.feature)?.lines ?? [];
    return (
      <Cell
        key={spec.feature}
        title={spec.title}
        subtitle={lines.length > 0 ? lines.join(" · ") : undefined}
        chevron
        onClick={() => navigate({ type: "push", page: { kind: "feature", chatID, spec, form: signal(initialForm(spec)) } })}
      />
    );
  }

  return (
    <>
      <Section>
        <div class="chat-card">
          <h1 class="chat-card-title settings-ellipsis">{detail.title}</h1>
          <div class="chat-card-id">{detail.id}</div>
          <div class="chat-card-badges">
            <Badge ok={rightsOK}>{rightsOK ? text.rightsOK : text.rightsMissing}</Badge>
            <Badge ok={detail.guard_assigned}>{detail.guard_assigned ? text.assigned : text.unassigned}</Badge>
          </div>
        </div>
        <dl class="stats-totals">
          <div><dt>{text.members}</dt><dd>{members.value === undefined ? "–" : formatCount(members.value)}</dd></div>
          <div><dt>{text.blockedTotal}</dt><dd>{formatCount(detail.blocked_total)}</dd></div>
          <div><dt>{text.blockedToday}</dt><dd>{formatCount(detail.blocked_today)}</dd></div>
        </dl>
      </Section>
      {settings && <Section header={text.groupManagement}>
        {features.map(settingsCell)}
      </Section>}
      <Section header={text.recordsAndLists}>
        <Cell title={text.applications} subtitle={detail.verifying > 0 ? text.verifying(detail.verifying) : undefined} chevron
          onClick={() => navigate({ type: "push", page: { kind: "applications", chatID, canEditSettings: detail.role === "owner" } })} />
        {detail.ads_today !== undefined && (
          <Cell title={text.adRecords} subtitle={detail.ads_today > 0 ? text.adsToday(detail.ads_today) : undefined} chevron
            onClick={() => navigate({ type: "push", page: { kind: "ads", chatID } })} />
        )}
        <Cell title={text.blacklist} chevron
          onClick={() => navigate({ type: "push", page: { kind: "lists", chatID, list: "blacklist" } })} />
      </Section>
      {settings && <Section header={text.groupSettings}>
        {access && settingsCell(access)}
        <Cell title={text.copySettings} chevron
          onClick={() => navigate({ type: "push", page: { kind: "copySettings", chatID, titles: features.map(spec => spec.title) } })} />
      </Section>}
      {settings && <Section>
        <Cell title={text.purgeChat} tone="danger" disabled={purging.value} onClick={() => void purge(detail.title)} />
        {purgeError.value && <p class="settings-field-error" role="alert">{purgeError.value}</p>}
      </Section>}
    </>
  );
}
