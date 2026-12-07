import "../shared/theme.css";
import "./verify.css";
import { request } from "../shared/api";
import { installDevTelegram } from "../shared/dev-telegram";
import { language } from "../shared/lang";
import { tg } from "../shared/tg";
import { requestBody, run } from "./app";
import { copies } from "./copy";
import { createWidget, loadTurnstile } from "./turnstile";
import { createView } from "./view";

if (import.meta.env.DEV) {
  installDevTelegram();
}
const lang = language();
document.documentElement.lang = lang === "zh" ? "zh-CN" : "en";
// Start the download early; a failure is reported when the widget renders.
void loadTurnstile().catch(() => undefined);

const view = createView(document.querySelector("main")!, copies[lang], {
  close: () => tg.close(),
  retry: () => dispatch({ type: "retry" }),
});

const dispatch = run({
  send: (call) => request("POST", `/api/v1/guard/${call.route}`, requestBody(call)),
  widget: createWidget({ box: view.widgetBox, language: lang, theme: () => tg.colorScheme() }),
  show: view.show,
  close: () => tg.close(),
});

tg.setHeaderColor("secondary_bg_color");
tg.setBackgroundColor("secondary_bg_color");
tg.expand();
tg.disableVerticalSwipes();
tg.ready();
