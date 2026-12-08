import { render } from "preact";
import "../shared/theme.css";
import { installDevTelegram } from "../shared/dev-telegram";
import { tg } from "../shared/tg";
import { App } from "./app";
import { syncDocumentLanguage } from "../shared/lang";
import { initialPages } from "./nav";
import { resetStack } from "./store";
import "./styles.css";

if (import.meta.env.DEV) {
  installDevTelegram();
}
syncDocumentLanguage();
resetStack(initialPages(location.pathname, tg.startParam()));
const root = document.getElementById("app");
if (root) {
  render(<App />, root);
}
tg.setHeaderColor("secondary_bg_color");
tg.setBackgroundColor("secondary_bg_color");
tg.ready();
