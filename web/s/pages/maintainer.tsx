import { useComputed, useSignal } from "@preact/signals";
import { useId } from "preact/hooks";
import { Banner, Cell, FullPage, Section, Skeleton, Switch, TextInput } from "../components";
import { ChatListCell } from "../components/chat-list-cell";
import type { ChatEntry } from "../components/chat-list-cell";
import { GroupIcon } from "../icons";
import { useMainButton } from "../main-button";
import { SpecForm } from "../schema/renderer";
import type { SettingsResponse } from "../schema/types";
import { call, saving, useLoad, useNavigate, useUnsavedChanges } from "../store";
import type { Load } from "../store";
import { settingsText } from "../text";
import { LoadError, MaintainerDenied, PageTitle } from "./common";

type Alerts = { etag: string; maintainers: boolean; status_channel: { id: number; title: string } | null };
type LoadFailure = Extract<Load<unknown>, { status: "error" }>;

export function useMaintainerLoad<T>(path: string) {
  return useLoad(() => call<T>("GET", path), path);
}

export function MaintainerLoadError({ failure, onRetry }: { failure: LoadFailure; onRetry?: () => void }) {
  return failure.httpStatus === 403
    ? <MaintainerDenied message={failure.message} />
    : <LoadError message={failure.message} onRetry={onRetry} />;
}

export function MaintainerPage({ hasClassifier }: { hasClassifier: boolean }) {
  const text = settingsText();
  const navigate = useNavigate();
  return (
    <>
      <PageTitle>{text.maintainer}</PageTitle>
      <Section>
        <Cell title={text.allChats} chevron onClick={() => navigate({ type: "push", page: { kind: "maintainerChats" } })} />
        <Cell title={text.globalBlacklist} chevron onClick={() => navigate({ type: "push", page: { kind: "globalBlacklist" } })} />
        {hasClassifier && (
          <Cell title={text.classifier} chevron onClick={() => navigate({ type: "push", page: { kind: "classifier" } })} />
        )}
        <Cell title={text.alerts} chevron onClick={() => navigate({ type: "push", page: { kind: "alerts" } })} />
        <Cell title={text.announcements} chevron onClick={() => navigate({ type: "push", page: { kind: "announcements" } })} />
        <Cell title={text.updates} chevron onClick={() => navigate({ type: "push", page: { kind: "updates" } })} />
      </Section>
    </>
  );
}

export function MaintainerChatsPage() {
  const text = settingsText();
  const navigate = useNavigate();
  const { load, reload } = useMaintainerLoad<{ chats: (ChatEntry & { owner_known: boolean })[] }>("/api/v1/maintainer/chats");
  const state = load.value;
  if (state.status === "loading") {
    return <Skeleton />;
  }
  if (state.status === "error") {
    return <MaintainerLoadError failure={state} onRetry={reload} />;
  }

  return (
    <>
      <PageTitle>{text.allChats}</PageTitle>
      {state.data.chats.length === 0
        ? <FullPage icon={<GroupIcon />} title={text.noChats} />
        : <Section>
          {state.data.chats.map(chat => (
            <ChatListCell
              key={chat.id}
              chat={chat}
              ownerKnown={chat.owner_known}
              onClick={() => navigate({
                type: "push",
                page: { kind: "maintainerChatSettings", group: { id: chat.id, title: chat.title } },
              })}
            />
          ))}
        </Section>}
    </>
  );
}

export function MaintainerChatSettingsPage({ group }: { group: { id: number; title: string } }) {
  const text = settingsText();
  const { load, reload } = useMaintainerLoad<SettingsResponse>(`/api/v1/maintainer/chats/${group.id}/settings`);
  const state = load.value;
  if (state.status === "loading") {
    return <Skeleton rows={4} />;
  }
  if (state.status === "error") {
    return <MaintainerLoadError failure={state} onRetry={state.httpStatus === 404 ? undefined : reload} />;
  }

  return (
    <>
      <PageTitle>{group.title}</PageTitle>
      <p class="settings-read-only">{text.readOnly}</p>
      {state.data.specs.map(spec => (
        <SpecForm key={spec.feature} spec={spec} values={spec.values} saved={spec.values} disabled onChange={() => undefined} />
      ))}
    </>
  );
}

const alertsPath = "/api/v1/maintainer/alerts";

function alertDraft(data: Alerts) {
  return { maintainers: data.maintainers, status_channel: String(data.status_channel?.id ?? "") };
}

export function AlertsPage() {
  const { load, reload } = useMaintainerLoad<Alerts>(alertsPath);
  const state = load.value;
  if (state.status === "loading") {
    return <Skeleton rows={2} />;
  }
  if (state.status === "error") {
    return <MaintainerLoadError failure={state} onRetry={reload} />;
  }
  return (
    <AlertsForm
      data={state.data}
      onForbidden={message => { load.value = { status: "error", message, httpStatus: 403 }; }}
    />
  );
}

function AlertsForm({ data, onForbidden }: { data: Alerts; onForbidden: (message: string) => void }) {
  const text = settingsText();
  const switchID = useId();
  const saved = useSignal(data);
  const form = useSignal(alertDraft(data));
  const banner = useSignal("");
  const channelError = useSignal("");
  const changed = useComputed(() => {
    const initial = alertDraft(saved.value);
    return initial.maintainers !== form.value.maintainers || initial.status_channel !== form.value.status_channel;
  });
  useUnsavedChanges(changed);

  async function save() {
    if (!changed.value || saving.value) {
      return;
    }
    saving.value = true;
    banner.value = "";
    channelError.value = "";
    const payload = { ...form.value, status_channel: form.value.status_channel.trim() };
    const result = await call<Alerts>("PUT", alertsPath, payload, { headers: { "If-Match": saved.value.etag } });
    saving.value = false;
    if (result.ok) {
      saved.value = result.data;
      form.value = alertDraft(result.data);
    } else if (result.status === 403) {
      onForbidden(result.message);
    } else if (result.status === 422 && result.code === "channel_unavailable") {
      channelError.value = result.message;
    } else {
      banner.value = result.message;
    }
  }

  useMainButton(changed.value ? { text: text.save, onClick: save, progress: saving.value } : undefined);
  const channelTitle = saved.value.status_channel?.title;
  return (
    <>
      {banner.value && <Banner message={banner.value} reveal />}
      <PageTitle>{text.alerts}</PageTitle>
      <Section header={text.alertRecipients}>
        <Cell
          title={<label htmlFor={switchID}>{text.alertMaintainers}</label>}
          value={
            <Switch
              id={switchID}
              checked={form.value.maintainers}
              disabled={saving.value}
              onChange={maintainers => { form.value = { ...form.value, maintainers }; }}
            />
          }
        />
      </Section>
      <Section header={text.statusChannel} footer={channelTitle ? `${channelTitle} · ${text.channelFooter}` : text.channelFooter}>
        <TextInput
          label={text.statusChannel}
          value={form.value.status_channel}
          placeholder={text.channelPlaceholder}
          disabled={saving.value}
          error={channelError.value}
          onChange={status_channel => {
            form.value = { ...form.value, status_channel };
            channelError.value = "";
          }}
        />
      </Section>
    </>
  );
}
