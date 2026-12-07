import { Cell, FullPage, Section, Skeleton } from "../components";
import { ChatListCell } from "../components/chat-list-cell";
import type { ChatEntry } from "../components/chat-list-cell";
import { GroupIcon } from "../icons";
import { call, useLoad, useNavigate } from "../store";
import { settingsText } from "../text";
import { LoadError } from "./common";

type MyChats = { chats: ChatEntry[]; maintainer: boolean };
const path = "/api/v1/me/chats";

export function HomePage() {
  const text = settingsText();
  const { load, reload } = useLoad(() => call<MyChats>("GET", path), path);
  const navigate = useNavigate();

  const state = load.value;
  if (state.status === "loading") {
    return <Skeleton rows={3} />;
  }
  if (state.status === "error") {
    return <LoadError message={state.message} onRetry={reload} />;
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
