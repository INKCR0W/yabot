import { Cell, FullPage, Section } from "../components";
import { ChatListCell } from "../components/chat-list-cell";
import { ListSkeleton } from "../components/loading";
import { GroupIcon } from "../icons";
import { choiceLabel } from "../language";
import { loadMyChats } from "../my-chats";
import { useLoad, useNavigate } from "../store";
import { settingsText } from "../text";
import { LoadError } from "./common";

export function HomePage() {
  const text = settingsText();
  const { load, reload } = useLoad(loadMyChats, "home");
  const navigate = useNavigate();

  const state = load.value;
  if (state.status === "loading") {
    return <ListSkeleton rows={4} avatar header={text.myChats} />;
  }
  if (state.status === "error") {
    return <LoadError message={state.message} onRetry={reload} />;
  }

  const { chats, maintainer, language = "" } = state.data;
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
        <Cell
          title={text.language}
          value={choiceLabel(language, text)}
          chevron
          onClick={() => navigate({ type: "push", page: { kind: "language", current: language } })}
        />
        <Cell title={text.myData} chevron onClick={() => navigate({ type: "push", page: { kind: "myData" } })} />
        {maintainer && (
          <Cell title={text.maintainer} chevron onClick={() => navigate({ type: "push", page: { kind: "maintainer" } })} />
        )}
      </Section>
    </>
  );
}
