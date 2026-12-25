import type { APIResult } from "../shared/api";
import { setLanguagePreference } from "../shared/lang";
import { mainAction, notInTelegram, start, step, type Call, type Effect, type Event, type Site, type State } from "./machine";

export type WidgetEvent = Extract<Event, { type: "token" | "widget-ready" | "widget-failed" | "script-failed" }>;

export type Deps = {
  send(call: Call): Promise<APIResult<unknown>>;
  widget: {
    render(site: Site, onEvent: (event: WidgetEvent) => void): void;
    reset(): void;
    retry(): void;
    drop(): void;
    isScriptLoaded(): boolean;
  };
  show(state: State): void;
  close(): void;
  isInTelegram: boolean;
};

const loadTimeoutMs = 30_000;
const closeDelayMs = 1_500;
const tickMs = 1_000;

export function run(deps: Deps): (event: Event) => void {
  let state: State;
  let loadTimer: ReturnType<typeof setTimeout> | undefined;

  const perform = (effect: Effect) => {
    switch (effect.type) {
      case "call": {
        const sentMs = Date.now();
        void deps.send(effect.call).then((response) => {
          // Switch before the state is shown, so the page and a first widget use the saved language.
          if (effect.call.route === "open" && response.ok) {
            setLanguagePreference((response.data as { language?: unknown } | null)?.language);
          }
          dispatch({ type: "response", call: effect.call, response, sentMs, nowMs: Date.now() });
        });
        return;
      }
      case "retry-later":
        setTimeout(() => {
          if (state.busyRetry === effect.retry) {
            perform({ type: "call", call: effect.retry.call });
          }
        }, effect.delayMs);
        return;
      case "render-widget":
        deps.widget.render(effect.site, dispatch);
        return;
      case "reset-widget":
        deps.widget.reset();
        return;
      case "retry-widget":
        deps.widget.retry();
        return;
      case "drop-widget":
        deps.widget.drop();
        return;
      case "load-timer":
        clearTimeout(loadTimer);
        loadTimer = setTimeout(() => dispatch({
          type: "load-timeout",
          code: deps.widget.isScriptLoaded() ? "widget_timeout" : "script_timeout",
        }), loadTimeoutMs);
        return;
      case "close-later":
        setTimeout(deps.close, closeDelayMs);
        return;
    }
  };

  const apply = ([next, effects]: [State, Effect[]]) => {
    state = next;
    if (state.screen === "passed" || mainAction(state) === "close") {
      clearInterval(ticker);
    }
    deps.show(state);
    effects.forEach(perform);
  };

  function dispatch(event: Event) {
    apply(step(state, event));
  }

  const ticker = setInterval(() => dispatch({ type: "tick", nowMs: Date.now() }), tickMs);
  apply(start(Date.now(), deps.isInTelegram ? undefined : notInTelegram));
  return dispatch;
}

// Telegram's apps inject a bridge into the page, and its web clients show the page in a frame, which the CSP allows
// only inside web.telegram.org. A plain browser tab has neither. Safari has no window.external.
export function isInTelegram(win: Window): boolean {
  if (win.parent !== win) {
    return true;
  }
  // Ad accounts fake the bridge in Chrome. On Windows, Telegram's apps use the Edge webview, which names Edge.
  const { userAgent } = win.navigator;
  if (userAgent.includes("Windows NT") && !userAgent.includes("Edg")) {
    return false;
  }
  return "TelegramWebviewProxy" in win || (win.external != null && "notify" in win.external);
}

// ticket comes from the t query parameter of a link sent in a private chat.
export function requestBody(call: Call, ticket: string | null): unknown {
  const extra = ticket ? { ticket } : {};
  switch (call.route) {
    case "open":
      return extra;
    case "submit":
      return { attempt: call.attempt, payload: { token: call.token }, ...extra };
    case "report":
      return { attempt: call.attempt, code: call.code, phase: call.phase, prior_code: call.priorCode, ...extra };
  }
}
