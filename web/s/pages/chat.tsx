import { useSignal } from "@preact/signals";
import { useEffect } from "preact/hooks";
import { tg } from "../../shared/tg";
import { Cell, Section, Skeleton } from "../components";
import { errorKind } from "../errors";
import type { SettingsResponse } from "../schema/types";
import { call, chatPath, useNavigate } from "../store";
import { settingsText } from "../text";
import { LoadError, PageTitle } from "./common";

type Summary = { feature: string; title: string; lines: string[] };
type ChatDetail = {
  id: number;
  title: string;
  state: "onboarding" | "active" | "degraded";
  guard_assigned: boolean;
  summaries: Summary[];
};
type Loaded = { detail: ChatDetail; settings: SettingsResponse };
type Load = { status: "loading" } | { status: "error"; message: string } | { status: "ready"; data: Loaded };

function Badge({ ok, children }: { ok: boolean; children: string }) {
  return <span class="settings-badge" data-tone={ok ? "ok" : "warn"}>{children}</span>;
}

export function ChatPage({ chatID }: { chatID: number }) {
  const text = settingsText();
  const load = useSignal<Load>({ status: "loading" });
  const navigate = useNavigate();
  const purging = useSignal(false);
  const purgeError = useSignal("");

  async function fetchChat() {
    load.value = { status: "loading" };
    const [detail, settings] = await Promise.all([
      call<ChatDetail>("GET", chatPath(chatID)),
      call<SettingsResponse>("GET", chatPath(chatID, "/settings")),
    ]);
    if (detail.ok && settings.ok) {
      load.value = { status: "ready", data: { detail: detail.data, settings: settings.data } };
      return;
    }
    const failure = !detail.ok ? detail : !settings.ok ? settings : undefined;
    if (failure && errorKind(failure) === "forbidden") {
      navigate({ type: "claim", chatID });
      return;
    }
    load.value = { status: "error", message: failure?.message ?? "" };
  }

  useEffect(() => {
    void fetchChat();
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
    return <Skeleton rows={4} />;
  }
  if (state.status === "error") {
    return <LoadError message={state.message} onRetry={fetchChat} />;
  }

  const { detail, settings } = state.data;
  const rightsOK = detail.state === "active";
  const rightsLabel = rightsOK ? text.rightsOK : detail.state === "onboarding" ? text.notAdmin : text.rightsMissing;
  return (
    <>
      <PageTitle>{detail.title}</PageTitle>
      <Section header={text.status}>
        <Cell title={text.botRights} value={<Badge ok={rightsOK}>{rightsLabel}</Badge>} />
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
              onClick={() => navigate({ type: "push", page: { kind: "feature", chatID, spec } })}
            />
          );
        })}
      </Section>
      <Section header={text.lists}>
        <Cell title={text.blacklist} chevron
          onClick={() => navigate({ type: "push", page: { kind: "lists", chatID, list: "blacklist" } })} />
        <Cell title={text.operators} chevron
          onClick={() => navigate({ type: "push", page: { kind: "lists", chatID, list: "operators" } })} />
      </Section>
      <Section>
        <Cell title={text.purgeChat} tone="danger" disabled={purging.value} onClick={() => void purge(detail.title)} />
        {purgeError.value && <p class="settings-field-error" role="alert">{purgeError.value}</p>}
      </Section>
    </>
  );
}
