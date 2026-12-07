import { FullPage } from "../components";
import { AlertIcon, CheckIcon, ReloadIcon, ToolIcon } from "../icons";
import { useMainButton } from "../main-button";
import { tg } from "../../shared/tg";
import { settingsText } from "../text";

export function LoadError({ message, onRetry }: { message: string; onRetry: () => void }) {
  const text = settingsText();
  useMainButton({ text: text.retry, onClick: onRetry });
  return <FullPage icon={<AlertIcon />} tone="error" title={text.loadFailed} message={message} />;
}

export function ExpiredPage() {
  const text = settingsText();
  useMainButton({ text: text.close, onClick: () => tg.close() });
  return <FullPage icon={<ReloadIcon />} title={text.expiredTitle} message={text.expiredMessage} />;
}

export function DonePage({ title, message }: { title: string; message: string }) {
  return <FullPage icon={<CheckIcon />} tone="success" title={title} message={message} />;
}

export function ComingSoon() {
  const text = settingsText();
  return <FullPage icon={<ToolIcon />} title={text.comingSoon} message={text.comingSoonMessage} />;
}

export function PageTitle({ children }: { children: string }) {
  return <h1 class="settings-page-title">{children}</h1>;
}
