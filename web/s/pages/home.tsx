import { useSignal } from "@preact/signals";
import { useEffect } from "preact/hooks";
import { Cell, FullPage, Section, Skeleton } from "../components";
import { GroupIcon } from "../icons";
import { call, useNavigate } from "../store";
import { settingsText } from "../text";
import type { SettingsText } from "../text";
import { LoadError } from "./common";

type ChatState = "onboarding" | "active" | "degraded";
type ChatEntry = { id: number; title: string; type: string; state: ChatState; guard_assigned: boolean };
type MyChats = { chats: ChatEntry[]; maintainer: boolean };
type Load = { status: "loading" } | { status: "error"; message: string } | { status: "ready"; data: MyChats };

function chatStatus(chat: ChatEntry, text: SettingsText): { line: string; warn: boolean } {
  switch (chat.state) {
    case "onboarding":
      return { line: text.chatOnboarding, warn: true };
    case "degraded":
      return { line: text.chatDegraded, warn: true };
    default:
      return chat.guard_assigned ? { line: text.chatWorking, warn: false } : { line: text.chatUnassigned, warn: false };
  }
}

function initial(title: string) {
  return (Array.from(title.trim())[0] ?? "#").toUpperCase();
}

export function HomePage() {
  const text = settingsText();
  const load = useSignal<Load>({ status: "loading" });
  const navigate = useNavigate();

  async function fetchChats() {
    load.value = { status: "loading" };
    const result = await call<MyChats>("GET", "/api/v1/me/chats");
    load.value = result.ok ? { status: "ready", data: result.data } : { status: "error", message: result.message };
  }

  useEffect(() => {
    void fetchChats();
  }, []);

  const state = load.value;
  if (state.status === "loading") {
    return <Skeleton rows={3} />;
  }
  if (state.status === "error") {
    return <LoadError message={state.message} onRetry={fetchChats} />;
  }

  const { chats, maintainer } = state.data;
  return (
    <>
      {chats.length === 0
        ? <FullPage icon={<GroupIcon />} title={text.emptyTitle} message={text.emptyHint} />
        : (
          <Section header={text.myChats}>
            {chats.map(chat => {
              const status = chatStatus(chat, text);
              return (
                <Cell
                  key={chat.id}
                  leading={<span class="settings-avatar" aria-hidden="true">{initial(chat.title)}</span>}
                  title={chat.title}
                  ellipsis
                  subtitle={<span data-tone={status.warn ? "danger" : undefined}>{status.line}</span>}
                  chevron
                  onClick={() => navigate({ type: "push", page: { kind: "chat", chatID: chat.id } })}
                />
              );
            })}
          </Section>
        )}
      <Section header={text.other}>
        <Cell title={text.myData} chevron onClick={() => navigate({ type: "push", page: { kind: "myData" } })} />
        {maintainer && (
          <Cell title={text.maintainer} chevron onClick={() => navigate({ type: "push", page: { kind: "maintainer" } })} />
        )}
      </Section>
    </>
  );
}
