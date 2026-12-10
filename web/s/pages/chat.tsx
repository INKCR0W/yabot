import { useSignal } from "@preact/signals";
import { useEffect, useMemo } from "preact/hooks";
import type { APIResult } from "../../shared/api";
import { tg } from "../../shared/tg";
import { historyDays } from "../applications";
import { Cell, Section } from "../components";
import { errorKind } from "../errors";
import { forgetChat, lastSeen, rememberChat } from "../last-seen";
import { forgetLists } from "../list-cache";
import type { SettingsResponse } from "../schema/types";
import { call, chatPath, createDelayedText, useLoad, useNavigate } from "../store";
import { settingsText } from "../text";
import { LoadError, PageTitle } from "./common";

type Summary = { feature: string; title: string; lines: string[] };
type ChatDetail = {
  id: number;
  title: string;
  state: "active" | "degraded";
  guard_assigned: boolean;
  summaries: Summary[];
};
type Loaded = { detail: ChatDetail; settings: SettingsResponse };

function Badge({ ok, children }: { ok: boolean; children: string }) {
  return <span class="settings-badge" data-tone={ok ? "ok" : "warn"}>{children}</span>;
}

// A 403 on either request wins over a temporary failure of the other, and lost access wins over other 403s.
export function combineChat(detail: APIResult<ChatDetail>, settings: APIResult<SettingsResponse>): APIResult<Loaded> {
  if (detail.ok && settings.ok) {
    return { ok: true, status: 200, data: { detail: detail.data, settings: settings.data } };
  }
  const failures = [detail, settings].flatMap(result => result.ok ? [] : [result]);
  return failures.find(failure => errorKind(failure) === "forbidden")
    ?? failures.find(failure => failure.status === 403)
    ?? failures[0]!;
}

const checkingDelayMs = 500;

// The detail request waits for Telegram to confirm the group, so a slow load says why.
function ChatLoading() {
  const text = settingsText();
  const label = useMemo(() => createDelayedText(text.loading, text.checkingChat, checkingDelayMs), []);
  useEffect(() => label.dispose, []);
  return (
    <div class="settings-loading" role="status">
      <span class="settings-spinner" aria-hidden="true" />
      <p class="settings-loading-text">{label.text.value}</p>
    </div>
  );
}

export function ChatPage({ chatID }: { chatID: number }) {
  const text = settingsText();
  const navigate = useNavigate();
  const purging = useSignal(false);
  const purgeError = useSignal("");

  const { load, checked, reload, refresh } = useLoad<Loaded>(
    async () => combineChat(...await Promise.all([
      call<ChatDetail>("GET", chatPath(chatID)),
      call<SettingsResponse>("GET", chatPath(chatID, "/settings")),
    ])),
    chatID,
    failure => {
      if (errorKind(failure) !== "forbidden") {
        return false;
      }
      navigate({ type: "claim", chatID });
      return true;
    },
    lastSeen<Loaded>(chatID),
  );

  // The owner may have changed the bot setup in Telegram meanwhile; the old content stays until the new one arrives.
  useEffect(() => tg.onActivated(() => void refresh()), [chatID]);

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
      forgetChat(chatID);
      forgetLists(chatID);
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
    forgetChat(chatID);
    return <LoadError message={state.message} onRetry={reload} />;
  }

  rememberChat(chatID, state.data);
  const { detail, settings } = state.data;
  const rightsOK = detail.state === "active";
  const days = historyDays(settings);
  return (
    <>
      <PageTitle>{detail.title}</PageTitle>
      <Section header={text.status} footer={text.guardDelay}>
        <Cell title={text.botRights} value={<Badge ok={rightsOK}>{rightsOK ? text.rightsOK : text.rightsMissing}</Badge>} />
        <Cell
          title={text.guardBot}
          value={<Badge ok={detail.guard_assigned}>{detail.guard_assigned ? text.assigned : text.unassigned}</Badge>}
        />
      </Section>
      <Section header={text.settings}>
        {settings.specs.map(spec => {
          const lines = detail.summaries.find(summary => summary.feature === spec.feature)?.lines ?? [];
          return (
            <Cell
              key={spec.feature}
              title={spec.title}
              subtitle={lines.length > 0 ? lines.join(" · ") : undefined}
              chevron
              disabled={!checked.value}
              onClick={() => navigate({ type: "push", page: { kind: "feature", chatID, spec } })}
            />
          );
        })}
      </Section>
      <Section header={text.recordsAndLists}>
        <Cell title={text.applications} subtitle={days === undefined ? undefined : text.keptDays(days)} chevron
          onClick={() => navigate({ type: "push", page: { kind: "applications", chatID } })} />
        <Cell title={text.blacklist} chevron
          onClick={() => navigate({ type: "push", page: { kind: "lists", chatID, list: "blacklist" } })} />
        <Cell title={text.operators} chevron
          onClick={() => navigate({ type: "push", page: { kind: "lists", chatID, list: "operators" } })} />
      </Section>
      <Section>
        <Cell title={text.purgeChat} tone="danger" disabled={purging.value || !checked.value} onClick={() => void purge(detail.title)} />
        {purgeError.value && <p class="settings-field-error" role="alert">{purgeError.value}</p>}
      </Section>
    </>
  );
}
