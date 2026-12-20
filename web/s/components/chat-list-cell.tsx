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
      // Telegram lets only groups assign a bot to join requests.
      return chat.guard_assigned || chat.type === "channel" ? { line: text.chatWorking, warn: false } : { line: text.chatUnassigned, warn: false };
  }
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
