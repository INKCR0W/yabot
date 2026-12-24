import { useSignal } from "@preact/signals";
import { Fragment } from "preact";
import { tg } from "../../shared/tg";
import { Cell, FullPage, Section } from "../components";
import type { ChatEntry } from "../components/chat-list-cell";
import { ListSkeleton } from "../components/loading";
import { ListIcon } from "../icons";
import { copyTargets, loadMyChats } from "../my-chats";
import { fitPopupTitle } from "../popup";
import { call, chatPath, saving, useLoad } from "../store";
import { settingsText } from "../text";
import { LoadError, PageTitle } from "./common";

type CopyResult = { copied: true } | { copied: false; message: string };

export function CopySettingsPage({ chatID, titles }: { chatID: number; titles: string[] }) {
  const text = settingsText();
  const { load, reload } = useLoad(loadMyChats, chatID);
  const results = useSignal<ReadonlyMap<number, CopyResult>>(new Map());

  async function copyTo(target: ChatEntry) {
    if (saving.value) {
      return;
    }
    saving.value = true;
    try {
      if (!(await tg.showPopup({
        title: fitPopupTitle(text.copyConfirmTitle, target.title),
        message: text.copyConfirmMessage,
        confirmText: text.copy,
        cancelText: text.cancel,
      }))) {
        return;
      }
      const result = await call("POST", chatPath(chatID, "/settings/copy"), { to: target.id });
      // A 403 may concern the target group, so it is shown here instead of opening the claim page.
      results.value = new Map(results.value).set(target.id, result.ok ? { copied: true } : { copied: false, message: result.message });
    } finally {
      saving.value = false;
    }
  }

  const state = load.value;
  if (state.status === "error") {
    return <LoadError message={state.message} onRetry={reload} />;
  }
  if (state.status === "loading") {
    return (
      <>
        <PageTitle>{text.copySettingsTitle}</PageTitle>
        <ListSkeleton rows={3} header={text.copyTo} />
      </>
    );
  }

  const targets = copyTargets(state.data.chats, chatID);
  return (
    <>
      <PageTitle>{text.copySettingsTitle}</PageTitle>
      {targets.length === 0
        ? <FullPage icon={<ListIcon />} title={text.noOtherGroups} message={text.noOtherGroupsHint} />
        : (
          <Section header={text.copyTo} footer={text.copyFooter(titles)}>
            {targets.map(target => {
              const result = results.value.get(target.id);
              return (
                <Fragment key={target.id}>
                  <Cell
                    title={target.title}
                    ellipsis
                    value={result?.copied ? <span class="settings-badge" data-tone="ok" role="status">{text.copied}</span> : undefined}
                    disabled={saving.value}
                    onClick={() => void copyTo(target)}
                  />
                  {result?.copied === false && <p class="settings-field-error" role="alert">{result.message}</p>}
                </Fragment>
              );
            })}
          </Section>
        )}
    </>
  );
}
