import { useSignal } from "@preact/signals";
import { useEffect } from "preact/hooks";
import { Cell, FullPage, Section, Skeleton } from "../components";
import { ChatListCell } from "../components/chat-list-cell";
import type { ChatEntry } from "../components/chat-list-cell";
import { GroupIcon } from "../icons";
import { call, useNavigate } from "../store";
import { settingsText } from "../text";
import { LoadError } from "./common";

type MyChats = { chats: ChatEntry[]; maintainer: boolean };
type Load = { status: "loading" } | { status: "error"; message: string } | { status: "ready"; data: MyChats };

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
            {chats.map(chat => (
              <ChatListCell
                key={chat.id}
                chat={chat}
                onClick={() => navigate({ type: "push", page: { kind: "chat", chatID: chat.id } })}
              />
            ))}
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
