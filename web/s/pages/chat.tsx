import { useSignal } from "@preact/signals";
import { tg } from "../../shared/tg";
import { Cell, Section, Skeleton } from "../components";
import { errorKind } from "../errors";
import type { SettingsResponse } from "../schema/types";
import { call, chatPath, useLoad, useNavigate } from "../store";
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

export function ChatPage({ chatID }: { chatID: number }) {
  const text = settingsText();
  const navigate = useNavigate();
  const purging = useSignal(false);
  const purgeError = useSignal("");

  const { load, reload } = useLoad<Loaded>(async () => {
    const [detail, settings] = await Promise.all([
      call<ChatDetail>("GET", chatPath(chatID)),
      call<SettingsResponse>("GET", chatPath(chatID, "/settings")),
    ]);
    if (detail.ok && settings.ok) {
      return { ok: true, status: 200, data: { detail: detail.data, settings: settings.data } };
    }
    const failure = !detail.ok ? detail : !settings.ok ? settings : undefined;
    if (failure && errorKind(failure) === "forbidden") {
      navigate({ type: "claim", chatID });
      return undefined;
    }
    return failure;
  }, chatID);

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
    return <LoadError message={state.message} onRetry={reload} />;
  }

  const { detail, settings } = state.data;
  const rightsOK = detail.state === "active";
  return (
    <>
      <PageTitle>{detail.title}</PageTitle>
      <Section header={text.status}>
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
