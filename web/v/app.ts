import type { APIResult } from "../shared/api";
import { setLanguagePreference } from "../shared/lang";
import { start, step, type Call, type Effect, type Event, type Site, type State } from "./machine";

export type WidgetEvent = Extract<Event, { type: "token" | "widget-ready" | "widget-failed" }>;

export type Deps = {
  send(call: Call): Promise<APIResult<unknown>>;
  widget: {
    render(site: Site, onEvent: (event: WidgetEvent) => void): void;
    reset(): void;
    retry(): void;
    drop(): void;
  };
  show(state: State): void;
  close(): void;
};

const loadTimeoutMs = 15_000;
const closeDelayMs = 1_500;
const tickMs = 1_000;

export function run(deps: Deps): (event: Event) => void {
  let state: State;

  const perform = (effect: Effect) => {
    switch (effect.type) {
      case "call":
        void deps.send(effect.call).then((response) => {
          // Switch before the state is shown, so the page and a first widget use the saved language.
          if (effect.call.route === "open" && response.ok) {
            setLanguagePreference((response.data as { language?: unknown } | null)?.language);
          }
          dispatch({ type: "response", call: effect.call, response, nowMs: Date.now() });
        });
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
        setTimeout(() => dispatch({ type: "load-timeout" }), loadTimeoutMs);
        return;
      case "close-later":
        setTimeout(deps.close, closeDelayMs);
        return;
    }
  };

  const apply = ([next, effects]: [State, Effect[]]) => {
    state = next;
    deps.show(state);
    effects.forEach(perform);
  };

  function dispatch(event: Event) {
    apply(step(state, event));
  }

  apply(start(Date.now()));
  setInterval(() => dispatch({ type: "tick", nowMs: Date.now() }), tickMs);
  return dispatch;
}

export function requestBody(call: Call): unknown {
  switch (call.route) {
    case "open":
      return {};
    case "submit":
      return { attempt: call.attempt, payload: { token: call.token } };
    case "report":
      return { attempt: call.attempt, code: call.code, phase: call.phase };
  }
}
