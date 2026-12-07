import { Cell } from "./index";
import { settingsText } from "../text";
import type { SettingsText } from "../text";

export type ChatEntry = {
  id: number;
  title: string;
  type: string;
  state: "onboarding" | "active" | "degraded";
  guard_assigned: boolean;
};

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

export function ChatListCell({ chat, ownerKnown, onClick }: {
  chat: ChatEntry;
  ownerKnown?: boolean;
  onClick: () => void;
}) {
  const text = settingsText();
  const status = chatStatus(chat, text);
  return (
    <Cell
      leading={<span class="settings-avatar" aria-hidden="true">{initial(chat.title)}</span>}
      title={chat.title}
      ellipsis
      subtitle={
        <>
          <span data-tone={status.warn ? "danger" : undefined}>{status.line}</span>
          {ownerKnown === false && ` · ${text.ownerUnknown}`}
        </>
      }
      chevron
      onClick={onClick}
    />
  );
}
