import { render } from "preact";
import "../shared/theme.css";
import { installDevTelegram } from "../shared/dev-telegram";
import { tg } from "../shared/tg";
import { App } from "./app";
import { syncDocumentLanguage } from "../shared/lang";
import { startMyChats } from "./my-chats";
import { initialPages } from "./nav";
import { resetStack } from "./store";
import "./styles.css";

if (import.meta.env.DEV) {
  installDevTelegram();
}
syncDocumentLanguage();
const pages = initialPages(location.pathname, tg.startParam());
// The privacy page is public and may open outside Telegram.
if (pages[0]?.kind === "home") {
  startMyChats(pages.length === 1);
}
resetStack(pages);
const root = document.getElementById("app");
if (root) {
  render(<App />, root);
}
tg.setHeaderColor("secondary_bg_color");
tg.setBackgroundColor("secondary_bg_color");
tg.ready();
