import { describe, expect, it } from "vitest";
import type { APIResult } from "../shared/api";
import { mainAction, notInTelegram, start, step, type Call, type Effect, type Event, type State } from "./machine";

const site = { site_key: "1x00000000000000000000AA", action: "guard", cdata: "abc" };
const open: Call = { route: "open" };

function presented(overrides: Record<string, unknown> = {}) {
  return {
    state: "presented",
    result: null,
    chat: { title: "Go 语言中文交流" },
    remaining_sec: 240,
    attempt: 1,
    max_attempts: 3,
    challenge: { kind: "turnstile", public: site },
    ...overrides,
  };
}

function ok(data: unknown): APIResult<unknown> {
  return { ok: true, status: 200, data };
}

function fail(status: number, code = "x"): APIResult<unknown> {
  return { ok: false, status, code, message: `message ${status}` };
}

function respond(call: Call, response: APIResult<unknown>, nowMs = 0): Event {
  return { type: "response", call, response, sentMs: nowMs, nowMs };
}

function run(events: Event[], from = start(0)[0]): [State, Effect[]] {
  let state = from;
  let effects: Effect[] = [];
  for (const event of events) {
    [state, effects] = step(state, event);
  }
  return [state, effects];
}

const drop: Effect = { type: "drop-widget" };
const reset: Effect[] = [{ type: "load-timer" }, { type: "reset-widget" }];

const ready: Event[] = [respond(open, ok(presented())), { type: "widget-ready" }];
const slow: Event = { type: "load-timeout", code: "script_timeout" };
const timedOut: Event[] = [slow, { type: "retry" }, slow];
const submit: Call = { route: "submit", attempt: 1, token: "t1" };
const submitted: Event[] = [...ready, { type: "token", token: "t1" }];

describe("start and open", () => {
  it("shows the skeleton and opens the session", () => {
    expect(start(5)).toEqual([expect.objectContaining({ screen: "loading", nowMs: 5 }), [{ type: "call", call: open }]]);
  });

  it.each(["presented", "verifying"])("shows the challenge for %s and renders the widget", (name) => {
    const [state, effects] = run([respond(open, ok(presented({ state: name })), 1_000)]);
    expect(state.screen).toBe("challenge");
    expect(state.session).toEqual({ title: "Go 语言中文交流", attempt: 1, maxAttempts: 3, deadlineMs: 241_000, site });
    expect(effects).toEqual([{ type: "render-widget", site }, { type: "load-timer" }]);
  });

  it.each([
    { result: "approved", expected: "approved" },
    { result: "declined", expected: "declined" },
    { result: "queued", expected: "queued" },
    { result: "expired", expected: "expired" },
    { result: "error", expected: "error" },
    { result: "withdrawn", expected: "error" },
    { result: null, expected: "error" },
  ])("shows the final $result result of a closed session", ({ result, expected }) => {
    const [state, effects] = run([respond(open, ok({ state: "closed", result }))]);
    expect(state).toMatchObject({ screen: "result", result: expected, isClientFail: false });
    expect(effects).toEqual([drop]);
  });

  it.each(["approved", "declined", "queued", null])("shows a deciding session with result %s as still in progress", (result) => {
    const [state, effects] = run([respond(open, ok({ state: "deciding", result }))]);
    expect(state.screen).toBe("deciding");
    expect(effects).toEqual([drop]);
    expect(mainAction(state)).toBe("close");
  });
});

describe("submit", () => {
  it("submits the token for the current attempt", () => {
    const [state, effects] = run(submitted);
    expect(state.screen).toBe("checking");
    expect(effects).toEqual([{ type: "call", call: submit }]);
  });

  it("moves to the next attempt on retry and resets the widget", () => {
    const [state, effects] = run([...submitted, respond(submit, ok({ result: "retry", attempt: 2 }))]);
    expect(state.screen).toBe("challenge");
    expect(state.session?.attempt).toBe(2);
    expect(effects).toEqual(reset);

    const [, next] = step(state, { type: "token", token: "t2" });
    expect(next).toEqual([{ type: "call", call: { route: "submit", attempt: 2, token: "t2" } }]);
  });

  it("submits the next attempt number the server returned", () => {
    const [state] = run([...submitted, respond(submit, ok({ result: "retry", attempt: 5 }))]);
    expect(step(state, { type: "token", token: "t2" })[1]).toEqual([
      { type: "call", call: { route: "submit", attempt: 5, token: "t2" } },
    ]);
  });

  it("ignores a second token while the submit is in flight", () => {
    const [state] = run(submitted);
    expect(step(state, { type: "token", token: "t2" })).toEqual([state, []]);
  });

  it.each(["processing", "approved"])("closes after %s", (result) => {
    const [state, effects] = run([...submitted, respond(submit, ok({ result }))]);
    expect(state.screen).toBe("passed");
    expect(effects).toEqual([drop, { type: "close-later" }]);
  });

  it.each([
    { result: "declined", expected: "declined" },
    { result: "queued", expected: "queued" },
    { result: "expired", expected: "expired" },
    { result: "error", expected: "error" },
    { result: "something_new", expected: "error" },
  ])("shows the result page for $result", ({ result, expected }) => {
    const [state, effects] = run([...submitted, respond(submit, ok({ result }))]);
    expect(state).toMatchObject({ screen: "result", result: expected, isClientFail: false });
    expect(effects).toEqual([drop]);
  });

  it("resyncs with open on 409 and resets the used widget", () => {
    const [state, effects] = run([...submitted, respond(submit, fail(409, "conflict"))]);
    expect(state.screen).toBe("loading");
    expect(effects).toEqual([{ type: "call", call: open }]);

    const [again, next] = step(state, respond(open, ok(presented({ attempt: 2 }))));
    expect(again.screen).toBe("challenge");
    expect(again.session?.attempt).toBe(2);
    expect(next).toEqual(reset);
  });

  it.each([0, 429])("reopens on manual retry after status %i and resets the used widget", (status) => {
    const [state, effects] = run([...submitted, respond(submit, fail(status))]);
    expect(state).toMatchObject({ screen: "error", error: { status, message: `message ${status}` } });
    expect(effects).toEqual([]);
    expect(mainAction(state)).toBe("retry");

    const [again, next] = step(state, { type: "retry" });
    expect(again.screen).toBe("loading");
    expect(next).toEqual([{ type: "call", call: open }]);
    expect(step(again, respond(open, ok(presented())))[1]).toEqual(reset);
  });

  it.each([404, 400, 500])("shows a closing error page for %i", (status) => {
    const [state] = run([...submitted, respond(submit, fail(status))]);
    expect(state).toMatchObject({ screen: "error", error: { status }, failed: undefined });
    expect(mainAction(state)).toBe("close");
    expect(step(state, { type: "retry" })[1]).toEqual([]);
  });

  it("asks to reopen on 401", () => {
    const [state] = run([...submitted, respond(submit, fail(401, "unauthorized"))]);
    expect(state.screen).toBe("reopen");
    expect(mainAction(state)).toBe("close");
  });
});

describe("open errors", () => {
  it.each([0, 429])("offers to repeat open after status %i", (status) => {
    const [state, effects] = run([respond(open, fail(status))]);
    expect(effects).toEqual([]);
    expect(state).toMatchObject({ screen: "error", failed: open });
    expect(step(state, { type: "retry" })).toEqual([expect.objectContaining({ screen: "loading" }), [{ type: "call", call: open }]]);
  });

  it("does not resync a conflicting open", () => {
    const [state, effects] = run([respond(open, fail(409))]);
    expect(state).toMatchObject({ screen: "error", failed: undefined });
    expect(effects).toEqual([{ type: "drop-widget" }]);
  });

  it.each([{ status: 401, screen: "reopen" }, { status: 404, screen: "error" }])("shows $screen for $status", ({ status, screen }) => {
    expect(run([respond(open, fail(status))])[0].screen).toBe(screen);
  });
});

describe("widget failures", () => {
  const report = (code: string, phase: "load" | "challenge", priorCode: string, attempt = 1): Effect[] =>
    [{ type: "drop-widget" }, { type: "call", call: { route: "report", attempt, code, phase, priorCode } }];

  it("retries after the first error and reports the second", () => {
    const [first, retry] = run([...ready, { type: "widget-failed", code: "300010", phase: "challenge" }]);
    expect(first).toMatchObject({ screen: "challenge", failures: 1 });
    expect(retry).toEqual(reset);

    const [second, effects] = step(first, { type: "widget-failed", code: "600010", phase: "challenge" });
    expect(second.screen).toBe("checking");
    expect(effects).toEqual(report("600010", "challenge", "300010"));
  });

  it("counts failures across attempts", () => {
    const [state, effects] = run([
      ...ready,
      { type: "widget-failed", code: "300010", phase: "challenge" },
      { type: "widget-ready" },
      { type: "token", token: "t1" },
      respond(submit, ok({ result: "retry", attempt: 2 })),
      { type: "widget-failed", code: "300010", phase: "challenge" },
    ]);
    expect(state.screen).toBe("checking");
    expect(effects).toEqual(report("300010", "challenge", "300010", 2));
  });

  it.each(["load_error", "unsupported"])("retries after the first %s and reports the second", (code) => {
    const [first, retry] = run([respond(open, ok(presented())), { type: "widget-failed", code, phase: "load" }]);
    expect(first).toMatchObject({ screen: "challenge", failures: 1 });
    expect(retry).toEqual([{ type: "retry-widget" }]);

    expect(step(first, { type: "widget-failed", code, phase: "load" })[1]).toEqual(report(code, "load", code));
  });

  it("counts a load error and a challenge error against the same budget", () => {
    const [, effects] = run([
      respond(open, ok(presented())),
      { type: "widget-failed", code: "load_error", phase: "load" },
      { type: "widget-ready" },
      { type: "widget-failed", code: "300010", phase: "challenge" },
    ]);
    expect(effects).toEqual(report("300010", "challenge", "load_error"));
  });

  it.each(["load", "challenge"] as const)("ignores a %s failure while the report is in flight", (phase) => {
    const [state] = run([respond(open, ok(presented())), ...timedOut]);
    expect(step(state, { type: "widget-failed", code: "300010", phase })).toEqual([state, []]);
  });

  it("offers a retry after the first timeout and reports the second", () => {
    const [waiting, none] = run([respond(open, ok(presented())), slow]);
    expect(waiting.screen).toBe("challenge");
    expect(mainAction(waiting)).toBe("retry");
    expect(none).toEqual([]);

    const [retried, effects] = step(waiting, { type: "retry" });
    expect(mainAction(retried)).toBeUndefined();
    expect(effects).toEqual([{ type: "load-timer" }, { type: "retry-widget" }]);
    expect(step(retried, { type: "retry" })).toEqual([retried, []]);

    expect(step(retried, { type: "load-timeout", code: "widget_timeout" })[1])
      .toEqual(report("widget_timeout", "load", "script_timeout"));
  });

  it("offers a retry after the script failed to load and reports the second failure", () => {
    const [waiting, none] = run([respond(open, ok(presented())), { type: "script-failed" }]);
    expect(waiting).toMatchObject({ screen: "challenge", failures: 0 });
    expect(mainAction(waiting)).toBe("retry");
    expect(none).toEqual([]);
    // The timer of the failed load may still run out before the retry.
    expect(step(waiting, slow)).toEqual([waiting, []]);

    const [retried, effects] = step(waiting, { type: "retry" });
    expect(effects).toEqual([{ type: "load-timer" }, { type: "retry-widget" }]);
    expect(step(retried, { type: "script-failed" })[1]).toEqual(report("load_error", "load", "load_error"));
  });

  it("withdraws the retry once the widget is ready and grants another for a later wait", () => {
    const [state] = run([respond(open, ok(presented())), slow, { type: "retry" }]);
    const [isReady] = step(state, { type: "widget-ready" });
    const [restarted] = step(isReady, { type: "widget-failed", code: "300010", phase: "challenge" });
    const [waiting, effects] = step(restarted, { type: "load-timeout", code: "widget_timeout" });
    expect(mainAction(waiting)).toBe("retry");
    expect(effects).toEqual([]);
    const [again] = step(waiting, { type: "widget-ready" });
    expect(mainAction(again)).toBeUndefined();
    expect(step(again, { type: "retry" })).toEqual([again, []]);
  });

  it("keeps the retry through an automatic retry and reports the second error", () => {
    const [first, effects] = run([
      respond(open, ok(presented())), slow, { type: "widget-failed", code: "load_error", phase: "load" },
    ]);
    expect(mainAction(first)).toBe("retry");
    expect(effects).toEqual([{ type: "retry-widget" }]);
    expect(step(first, { type: "widget-failed", code: "load_error", phase: "load" })[1])
      .toEqual(report("load_error", "load", "script_timeout"));
  });

  it("waits again after a timeout that passed during the expiry re-open", () => {
    const [, effects] = run([
      respond(open, ok(presented())),
      { type: "tick", nowMs: 240_000 },
      slow,
      respond(open, ok(presented({ remaining_sec: 5 })), 240_000),
    ]);
    expect(effects).toEqual([{ type: "load-timer" }]);
  });

  describe("when the script fails while the expiry re-open is in flight", () => {
    const failed: Event = { type: "script-failed" };
    const expired: Event = { type: "tick", nowMs: 240_000 };
    const first: Event[] = [respond(open, ok(presented())), expired, failed];
    const second: Event[] = [respond(open, ok(presented())), failed, { type: "retry" }, expired, failed];
    const reopened = respond(open, ok(presented({ remaining_sec: 5 })), 240_000);

    it.each([{ name: "first", events: first }, { name: "second", events: second }])(
      "waits for the session after the $name failure", ({ events }) => {
        const [state, effects] = run(events);
        expect(state.screen).toBe("loading");
        expect(effects).toEqual([]);
      });

    it("offers the retry once the session is back", () => {
      const [state, effects] = run([...first, reopened]);
      expect(state.screen).toBe("challenge");
      expect(mainAction(state)).toBe("retry");
      expect(effects).toEqual([]);
    });

    it("reports once the session is back if the retry was used", () => {
      expect(run([...second, reopened])[1]).toEqual(report("load_error", "load", "load_error"));
    });

    // The script may also fail after the re-open did, while the page waits for the applicant to try again.
    it.each([
      { name: "offers the retry", events: first, action: "retry", effects: [] },
      { name: "reports", events: second, action: undefined, effects: report("load_error", "load", "load_error") },
    ])("$name when the failure follows a re-open that could not connect", ({ events, action, effects }) => {
      const offline = run([...events.slice(0, -1), respond(open, fail(0), 240_000), failed])[0];
      expect(offline.screen).toBe("error");
      const [state, last] = run([{ type: "retry" }, reopened], offline);
      expect(mainAction(state)).toBe(action);
      expect(last).toEqual(effects);
    });

    it.each([{ name: "first", events: first }, { name: "second", events: second }])(
      "shows the result after the $name failure if the session is over", ({ events }) => {
        const [state, effects] = run([...events, respond(open, ok({ state: "closed", result: "expired" }))]);
        expect(state).toMatchObject({ screen: "result", result: "expired", isClientFail: false });
        expect(effects).toEqual([drop]);
      });
  });

  it("still offers the retry after the expiry re-open, but not while it is in flight", () => {
    const [opening] = run([respond(open, ok(presented())), slow, { type: "tick", nowMs: 240_000 }]);
    expect(mainAction(opening)).toBeUndefined();
    expect(step(opening, { type: "retry" })).toEqual([opening, []]);
    const [state, effects] = step(opening, respond(open, ok(presented({ remaining_sec: 5 })), 240_000));
    expect(mainAction(state)).toBe("retry");
    expect(effects).toEqual([]);
  });

  it("ignores the load timeout once the widget rendered", () => {
    expect(run([...ready, slow])[1]).toEqual([]);
  });
});

describe("report", () => {
  const sent: Call = { route: "report", attempt: 1, code: "script_timeout", phase: "load", priorCode: "script_timeout" };
  const reported: Event[] = [respond(open, ok(presented())), ...timedOut];

  it("ignores widget failures after giving up", () => {
    const [state] = run([...reported, respond(sent, fail(503))]);
    expect(step(state, { type: "widget-failed", code: "1", phase: "challenge" })[1]).toEqual([]);
    expect(step(state, slow)[1]).toEqual([]);
  });

  it.each(["declined", "queued"])("shows the client failure page for %s", (result) => {
    const [state] = run([...reported, respond(sent, ok({ result }))]);
    expect(state).toMatchObject({ screen: "result", result, isClientFail: true });
  });

  it.each(["expired", "error", "unknown"])("shows the plain result page for %s", (result) => {
    const [state] = run([...reported, respond(sent, ok({ result }))]);
    expect(state).toMatchObject({ screen: "result", result: result === "expired" ? "expired" : "error", isClientFail: false });
  });

  it("shows an approval in progress without closing", () => {
    expect(run([...reported, respond(sent, ok({ result: "processing" }))])).toEqual([
      expect.objectContaining({ screen: "deciding" }),
      [drop],
    ]);
  });

  it("shows a final approval without closing", () => {
    expect(run([...reported, respond(sent, ok({ result: "approved" }))])).toEqual([
      expect.objectContaining({ screen: "result", result: "approved", isClientFail: false }),
      [drop],
    ]);
  });

  it("resyncs on 409 and reports again for the current attempt instead of rendering the widget", () => {
    const [state, effects] = run([...reported, respond(sent, fail(409))]);
    expect(effects).toEqual([{ type: "call", call: open }]);

    const [, next] = step(state, respond(open, ok(presented({ attempt: 2 }))));
    expect(next).toEqual([{ type: "drop-widget" }, { type: "call", call: { ...sent, attempt: 2 } }]);
  });

  it("shows the result when the resync finds the session closed", () => {
    const [state] = run([...reported, respond(sent, fail(409)), respond(open, ok({ state: "closed", result: "queued" }))]);
    expect(state).toMatchObject({ screen: "result", result: "queued" });
  });

  it("offers to repeat the same report after status 429", () => {
    const [state, effects] = run([...reported, respond(sent, fail(429))]);
    expect(effects).toEqual([]);
    expect(step(state, { type: "retry" })[1]).toEqual([{ type: "call", call: sent }]);
  });

  it.each(["script_timeout", "load_error"])("offers to verify from the start when a %s report cannot connect", (code) => {
    const failure: Event = code === "load_error" ? { type: "script-failed" } : slow;
    const [state, effects] = run([
      respond(open, ok(presented())), failure, { type: "retry" }, failure, respond({ ...sent, code }, fail(0)),
    ]);
    expect(mainAction(state)).toBe("retry");
    expect(effects).toEqual([]);
    const [opening, call] = step(state, { type: "retry" });
    expect(call).toEqual([{ type: "call", call: open }]);
    const [challenge, render] = step(opening, respond(open, ok(presented())));
    expect(challenge.screen).toBe("challenge");
    expect(render).toEqual([{ type: "render-widget", site }, { type: "load-timer" }]);

    // Whatever goes wrong next, the log still names what went wrong first.
    const other: Event = code === "load_error" ? slow : { type: "script-failed" };
    const [, last] = run([other, { type: "retry" }, other], challenge);
    expect(last).toContainEqual({ type: "call", call: expect.objectContaining({ route: "report", priorCode: code }) });
  });

  it.each([
    { name: "a widget error", from: start(0)[0], call: { ...sent, code: "300010", phase: "challenge" } as Call },
    { name: "a silent widget", from: start(0)[0], call: { ...sent, code: "widget_timeout" } as Call },
    { name: "an unsupported browser", from: start(0)[0], call: { ...sent, code: "unsupported" } as Call },
    { name: "a page outside Telegram", from: start(0, notInTelegram)[0], call: { ...sent, ...notInTelegram } as Call },
  ])("offers to repeat the report of $name when it cannot connect", ({ from, call }) => {
    const [state] = run([respond(open, ok(presented())), respond(call, fail(0))], from);
    expect(step(state, { type: "retry" })[1]).toEqual([{ type: "call", call }]);
  });
});

describe("countdown", () => {
  it("counts down and opens again once when time runs out", () => {
    const [state, effects] = run([...ready, { type: "tick", nowMs: 239_000 }]);
    expect(state.nowMs).toBe(239_000);
    expect(effects).toEqual([]);

    const [expired, reopen] = step(state, { type: "tick", nowMs: 240_000 });
    expect(expired.screen).toBe("loading");
    expect(reopen).toEqual([{ type: "call", call: open }]);
  });

  it("does not open again while the server still reports no time left", () => {
    const [state] = run([
      ...ready,
      { type: "tick", nowMs: 240_000 },
      respond(open, ok(presented({ remaining_sec: 0 })), 240_000),
      { type: "tick", nowMs: 241_000 },
    ]);
    expect(state.screen).toBe("challenge");
    expect(step(state, { type: "tick", nowMs: 250_000 })[1]).toEqual([]);
  });

  it("counts down again when the server grants more time", () => {
    const [state] = run([
      ...ready,
      { type: "tick", nowMs: 240_000 },
      respond(open, ok(presented({ remaining_sec: 5 })), 240_000),
    ]);
    expect(step(state, { type: "tick", nowMs: 245_000 })[1]).toEqual([{ type: "call", call: open }]);
  });

  it("resets the widget if it gave a token while the session was opened again", () => {
    const [state, effects] = run([
      ...ready,
      { type: "tick", nowMs: 240_000 },
      { type: "token", token: "lost" },
      respond(open, ok(presented({ remaining_sec: 5 })), 240_000),
    ]);
    expect(state.screen).toBe("challenge");
    expect(effects).toEqual(reset);
  });

  it("does not open while a check is running", () => {
    expect(run([...submitted, { type: "tick", nowMs: 300_000 }])[1]).toEqual([]);
  });
});

it("tells an applicant declined for their name or bio apart from the others", () => {
  const result = (data: object) => run([...submitted, respond(submit, ok(data))])[0];
  expect(result({ result: "declined", ad_profile: true })).toMatchObject({
    screen: "result", result: "declined", isAdProfile: true, isClientFail: false,
  });
  expect(result({ result: "declined" }).isAdProfile).toBeFalsy();
});

describe("stray events", () => {
  it.each([
    { name: "token", event: { type: "token", token: "late" } as Event },
    { name: "widget error", event: { type: "widget-failed", code: "1", phase: "challenge" } as Event },
  ])("ignores a $name after the result", ({ event }) => {
    const [state] = run([...submitted, respond(submit, ok({ result: "declined" }))]);
    expect(step(state, event)[1]).toEqual([]);
  });

  it("has no main button while loading, in the challenge or while checking", () => {
    expect(mainAction(start(0)[0])).toBeUndefined();
    expect(mainAction(run(ready)[0])).toBeUndefined();
    expect(mainAction(run(submitted)[0])).toBeUndefined();
    expect(mainAction(run([...submitted, respond(submit, ok({ result: "queued" }))])[0])).toBe("close");
  });
});
