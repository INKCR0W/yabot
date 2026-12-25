import type { APIResult } from "../shared/api";

export type Outcome = "approved" | "declined" | "queued" | "expired" | "error";

export type Site = { site_key: string; action: string; cdata: string };

export type Call =
  | { route: "open" }
  | { route: "submit"; attempt: number; token: string }
  | { route: "report"; attempt: number; code: string; phase: "load" | "challenge"; priorCode?: string };

type BusyRetry = { call: Call; count: number };

type Session = {
  title: string;
  attempt: number;
  maxAttempts: number;
  deadlineMs: number;
  site: Site;
};

export type Screen = "loading" | "challenge" | "checking" | "passed" | "deciding" | "result" | "error" | "reopen";

export type State = {
  screen: Screen;
  nowMs: number;
  session?: Session;
  result?: Outcome;
  isClientFail?: boolean;
  isAdProfile?: boolean;
  error?: { status: number; message: string };
  failed?: Call;
  busyRetry?: BusyRetry;
  widget: "none" | "loading" | "ready";
  // A token was handed out, so the widget must be reset before it can produce another one.
  isTokenUsed: boolean;
  failures: number;
  // The script failed to load or the wait for a ready widget ran out, and the page offers a manual retry.
  isSlow: boolean;
  // The manual retry of the current wait was used; a ready widget gives it back.
  isLoadRetried: boolean;
  firstCode?: string;
  // Set once the widget is given up. While set, the page only reports and never submits.
  giveUp?: { code: string; phase: "load" | "challenge"; priorCode?: string };
  isExpiryReopened: boolean;
};

export type Event =
  | { type: "response"; call: Call; response: APIResult<unknown>; sentMs: number; nowMs: number }
  | { type: "tick"; nowMs: number }
  | { type: "token"; token: string }
  | { type: "widget-ready" }
  | { type: "widget-failed"; code: string; phase: "load" | "challenge" }
  | { type: "script-failed" }
  | { type: "load-timeout"; code: "script_timeout" | "widget_timeout" }
  | { type: "retry" };

export type Effect =
  | { type: "call"; call: Call }
  | { type: "retry-later"; retry: BusyRetry; delayMs: number }
  | { type: "render-widget"; site: Site }
  | { type: "reset-widget" }
  | { type: "retry-widget" }
  | { type: "load-timer" }
  | { type: "drop-widget" }
  | { type: "close-later" };

export type Step = [State, Effect[]];

type OpenData = {
  state?: string;
  result?: string | null;
  chat?: { title?: string };
  remaining_sec?: number;
  attempt?: number;
  max_attempts?: number;
  challenge?: { public?: Site };
};

// attempt is the next attempt number and comes only with retry. ad_profile comes with a decline for the name or bio.
type ResultData = { result?: string; attempt: number; ad_profile?: boolean };

const outcomes: readonly string[] = ["approved", "declined", "queued", "expired", "error"];
const busyDelaysMs = [1000, 2000];

export function toOutcome(value: unknown): Outcome {
  return typeof value === "string" && outcomes.includes(value) ? value as Outcome : "error";
}

// Reported instead of verifying when the page was not opened by a Telegram client.
export const notInTelegram = { code: "not_in_telegram", phase: "load" } as const;

export function start(nowMs: number, giveUp?: State["giveUp"]): Step {
  const state: State = {
    screen: "loading", nowMs, widget: "none", isTokenUsed: false, failures: 0, isSlow: false, isLoadRetried: false,
    isExpiryReopened: false, giveUp,
  };
  return [state, [{ type: "call", call: { route: "open" } }]];
}

function call(state: State, next: Call): Step {
  const screen = next.route === "open" ? "loading" : "checking";
  return [{ ...state, screen, failed: undefined, error: undefined }, [{ type: "call", call: next }]];
}

function report(state: State, session: Session, giveUp: NonNullable<State["giveUp"]>): Step {
  const [next, effects] = call({ ...state, giveUp, session }, { route: "report", attempt: session.attempt, ...giveUp });
  return [next, [{ type: "drop-widget" }, ...effects]];
}

function resetWidget(state: State): Step {
  return [{ ...state, widget: "loading", isTokenUsed: false }, [{ type: "load-timer" }, { type: "reset-widget" }]];
}

function showChallenge(state: State, session: Session): Step {
  if (state.giveUp) {
    return report(state, session, state.giveUp);
  }
  const next: State = { ...state, screen: "challenge", session };
  if (next.widget === "none") {
    return [{ ...next, widget: "loading" }, [{ type: "render-widget", site: session.site }, { type: "load-timer" }]];
  }
  if (next.isTokenUsed && next.widget === "ready") {
    return resetWidget(next);
  }
  if (next.widget === "loading" && !next.isSlow) {
    // The timer may have run out while another screen was shown.
    return [next, [{ type: "load-timer" }]];
  }
  return [next, []];
}

// Pages the session never leaves; a render still waiting for the script is no longer needed.
function finish(state: State): Step {
  return [state, [{ type: "drop-widget" }]];
}

function showResult(state: State, value: unknown, isClientFail = false): Step {
  const result = toOutcome(value);
  const clientFail = isClientFail && (result === "declined" || result === "queued");
  return finish({ ...state, screen: "result", result, isClientFail: clientFail });
}

function onOpen(state: State, data: OpenData, sentMs: number): Step {
  // A deciding session is still executing its decision, which may yet end differently.
  if (data.state === "deciding") {
    return finish({ ...state, screen: "deciding" });
  }
  if (data.state !== "presented" && data.state !== "verifying") {
    return showResult(state, data.result);
  }
  const remainingSec = data.remaining_sec ?? 0;
  const session: Session = {
    title: data.chat?.title ?? "",
    attempt: data.attempt ?? 1,
    maxAttempts: data.max_attempts ?? 1,
    // The app may have been suspended before the response was handled. Count from the request; if that
    // ends too early, the page asks the server again.
    deadlineMs: sentMs + remainingSec * 1000,
    site: data.challenge?.public ?? { site_key: "", action: "", cdata: "" },
  };
  const isExpiryReopened = remainingSec > 0 ? false : state.isExpiryReopened;
  return showChallenge({ ...state, isExpiryReopened }, session);
}

function isScriptMissing(code: string): boolean {
  return code === "load_error" || code === "script_timeout";
}

function onFailure(state: State, failed: Call, response: Extract<APIResult<unknown>, { ok: false }>): Step {
  if (response.status === 401) {
    return finish({ ...state, screen: "reopen" });
  }
  if (response.status === 409 && failed.route !== "open") {
    return call(state, { route: "open" });
  }
  if (response.status === 0 && failed.route === "report" && isScriptMissing(failed.code)) {
    // Our own server is out of reach too, so the script says nothing about the applicant: verify from the start.
    state = { ...start(state.nowMs)[0], firstCode: state.firstCode };
    failed = { route: "open" };
  }
  const isRetryable = response.status === 0 || response.status === 429 || response.status === 503;
  const next: State = {
    ...state,
    screen: "error",
    error: { status: response.status, message: response.message },
    failed: isRetryable ? failed : undefined,
  };
  return isRetryable ? [next, []] : finish(next);
}

function onResponse(state: State, sent: Call, response: APIResult<unknown>, sentMs: number, nowMs: number): Step {
  if (!response.ok && response.status === 503) {
    const count = state.busyRetry?.count ?? 0;
    const delayMs = busyDelaysMs[count];
    if (delayMs !== undefined) {
      const retry = { call: sent, count: count + 1 };
      return [{ ...state, nowMs, busyRetry: retry }, [{ type: "retry-later", retry, delayMs }]];
    }
  }
  state = { ...state, nowMs, busyRetry: undefined };
  if (!response.ok) {
    return onFailure(state, sent, response);
  }
  if (sent.route === "open") {
    return onOpen(state, response.data as OpenData, sentMs);
  }
  const data = response.data as ResultData;
  if (sent.route === "submit" && data.result === "retry" && state.session) {
    return showChallenge(state, { ...state.session, attempt: data.attempt });
  }
  if (sent.route === "submit" && (data.result === "processing" || data.result === "approved")) {
    const [next, effects] = finish({ ...state, screen: "passed" });
    return [next, [...effects, { type: "close-later" }]];
  }
  if (data.result === "processing") {
    return finish({ ...state, screen: "deciding" });
  }
  return showResult({ ...state, isAdProfile: data.ad_profile }, data.result, sent.route === "report");
}

function onWidgetFailure(state: State, code: string, phase: "load" | "challenge"): Step {
  if (state.screen !== "challenge" || !state.session || state.giveUp) {
    return [state, []];
  }
  return report(state, state.session, { code, phase, priorCode: state.firstCode });
}

// Widget errors and unsupported share one budget: the first retries, the second gives up.
function onCountedFailure(state: State, code: string, phase: "load" | "challenge"): Step {
  if (state.screen !== "challenge" || state.giveUp) {
    return [state, []];
  }
  const failures = state.failures + 1;
  if (failures < 2) {
    const next = { ...state, failures, firstCode: state.firstCode ?? code };
    return next.widget === "ready" ? resetWidget(next) : [next, [{ type: "retry-widget" }]];
  }
  return onWidgetFailure({ ...state, failures }, code, phase);
}

// The first failure leaves the retry to the applicant, whose network may need a moment; the next one reports. Nothing
// is loading afterwards, so a failure that arrives while the session is re-opened counts once the session is back.
function onScriptFailure(state: State): Step {
  const code = "load_error";
  if (!state.isLoadRetried) {
    return [{ ...state, isSlow: true, firstCode: state.firstCode ?? code }, []];
  }
  const giveUp = { code, phase: "load", priorCode: state.firstCode } as const;
  return state.screen === "challenge" && state.session
    ? report(state, state.session, giveUp)
    : [{ ...state, giveUp }, []];
}

function onLoadTimeout(state: State, code: string): Step {
  if (state.screen !== "challenge" || state.widget === "ready") {
    return [state, []];
  }
  if (!state.isLoadRetried) {
    return [{ ...state, isSlow: true, firstCode: state.firstCode ?? code }, []];
  }
  return onWidgetFailure(state, code, "load");
}

export function step(state: State, event: Event): Step {
  switch (event.type) {
    case "response":
      return onResponse(state, event.call, event.response, event.sentMs, event.nowMs);
    case "tick": {
      const next = { ...state, nowMs: event.nowMs };
      const isExpired = next.session !== undefined && event.nowMs >= next.session.deadlineMs;
      if (next.screen !== "challenge" || !isExpired || next.isExpiryReopened) {
        return [next, []];
      }
      return call({ ...next, isExpiryReopened: true }, { route: "open" });
    }
    case "token":
      if (state.screen !== "challenge" || !state.session) {
        // The widget gives each token once, so it must be reset if the challenge comes back.
        return [{ ...state, isTokenUsed: true }, []];
      }
      return call({ ...state, isTokenUsed: true }, { route: "submit", attempt: state.session.attempt, token: event.token });
    case "widget-ready":
      return [{ ...state, widget: "ready", isSlow: false, isLoadRetried: false }, []];
    case "widget-failed":
      return onCountedFailure(state, event.code, event.phase);
    case "script-failed":
      return onScriptFailure(state);
    case "load-timeout":
      return onLoadTimeout(state, event.code);
    case "retry":
      if (state.screen === "challenge" && state.isSlow) {
        return [{ ...state, isSlow: false, isLoadRetried: true }, [{ type: "load-timer" }, { type: "retry-widget" }]];
      }
      if (state.screen !== "error" || !state.failed) {
        return [state, []];
      }
      return call(state, state.failed.route === "submit" ? { route: "open" } : state.failed);
  }
}

export function mainAction(state: State): "close" | "retry" | undefined {
  switch (state.screen) {
    case "deciding":
    case "result":
    case "reopen":
      return "close";
    case "error":
      return state.failed ? "retry" : "close";
    case "challenge":
      return state.isSlow ? "retry" : undefined;
    default:
      return undefined;
  }
}
