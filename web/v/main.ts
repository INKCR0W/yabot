import "../shared/theme.css";
import "./verify.css";
import { request } from "../shared/api";
import { installDevTelegram } from "../shared/dev-telegram";
import { language } from "../shared/lang";
import { tg } from "../shared/tg";
import { isInTelegram, requestBody, run } from "./app";
import { createWidget } from "./turnstile";
import { createView } from "./view";

if (import.meta.env.DEV) {
  installDevTelegram();
}
const view = createView(document.querySelector("main")!, {
  close: () => tg.close(),
  retry: () => dispatch({ type: "retry" }),
});

const ticket = new URLSearchParams(location.search).get("t");
// The development stand-in for the client runs in a plain tab.
const isInside = import.meta.env.DEV || isInTelegram(window);
const widget = createWidget({ box: view.widgetBox, language, theme: () => tg.colorScheme() });
const dispatch = run({
  send: (call) => request("POST", `/api/v1/guard/${call.route}`, requestBody(call, ticket)),
  widget,
  show: view.show,
  close: () => tg.close(),
  isInTelegram: isInside,
});
if (isInside) {
  widget.preload();
}

tg.setHeaderColor("secondary_bg_color");
tg.setBackgroundColor("secondary_bg_color");
tg.expand();
tg.disableVerticalSwipes();
tg.ready();
