import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { request, type APIResult } from "../shared/api";
import { language, setLanguagePreference } from "../shared/lang";
import { isInTelegram, requestBody, run, type Deps, type WidgetEvent } from "./app";
import { mainAction, type Call, type State } from "./machine";
import { createWidget, loadTurnstile, type Turnstile } from "./turnstile";

const site = { site_key: "1x00000000000000000000AA", action: "guard", cdata: "abc" };
const presented = {
  state: "presented",
  result: null,
  chat: { title: "Group" },
  remaining_sec: 30,
  attempt: 1,
  max_attempts: 3,
  challenge: { kind: "turnstile", public: site },
};

const patient = { ...presented, remaining_sec: 200 };

beforeEach(() => vi.useFakeTimers({ now: 0 }));
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

function setup(responses: Partial<Record<Call["route"], APIResult<unknown>[]>>, isWidgetReady = true, isInTelegram = true) {
  const calls: Call[] = [];
  const states: State[] = [];
  let emit: (event: WidgetEvent) => void = () => {};
  const deps: Deps = {
    send: async (call) => {
      calls.push(call);
      return responses[call.route]!.shift()!;
    },
    widget: {
      render: vi.fn((_site, onEvent) => {
        emit = onEvent;
        if (isWidgetReady) {
          onEvent({ type: "widget-ready" });
        }
      }),
      reset: vi.fn(),
      retry: vi.fn(),
      drop: vi.fn(),
      isScriptLoaded: () => true,
    },
    show: vi.fn((state: State) => states.push(state)),
    close: vi.fn(),
    isInTelegram,
  };
  const dispatch = run(deps);
  return { calls, deps, dispatch, last: () => states.at(-1)!, emit: (event: WidgetEvent) => emit(event) };
}

const ok = (data: unknown): APIResult<unknown> => ({ ok: true, status: 200, data });

it.each([
  ["result", ok({ state: "closed", result: "declined" })],
  ["deciding", ok({ state: "deciding" })],
  ["reopen", { ok: false, status: 401, code: "unauthorized", message: "Reopen" }],
  ["error", { ok: false, status: 404, code: "not_found", message: "Ended" }],
] as const)("stops updating the %s screen after open", async (screen, response) => {
  const app = setup({ open: [response] });
  await vi.advanceTimersByTimeAsync(0);
  expect(app.last().screen).toBe(screen);
  vi.mocked(app.deps.show).mockClear();
  await vi.advanceTimersByTimeAsync(60_000);
  expect(app.deps.show).not.toHaveBeenCalled();
  expect(vi.getTimerCount()).toBe(0);
});

describe("busy requests", () => {
  const busy = { ok: false, status: 503, code: "busy", message: "Busy" } as const;
  const open: Call = { route: "open" };
  const submit: Call = { route: "submit", attempt: 1, token: "first" };
  const report: Call = { route: "report", attempt: 1, code: "widget_timeout", phase: "load", priorCode: "widget_timeout" };

  it.each([open, submit, report])("retries $route after one and two seconds before offering manual retry", async call => {
    const failures = [busy, busy, busy];
    const app = setup({
      open: call.route === "open" ? [...failures, ok(presented)] : [ok(presented), ok(presented)],
      submit: [...failures, ok({ result: "approved" })],
      report: [...failures, ok({ result: "queued" })],
    }, call.route !== "report");
    await vi.advanceTimersByTimeAsync(0);
    if (call.route === "submit") {
      app.emit({ type: "token", token: call.token });
    } else if (call.route === "report") {
      app.dispatch({ type: "load-timeout", code: "widget_timeout" });
      app.dispatch({ type: "retry" });
      app.dispatch({ type: "load-timeout", code: "widget_timeout" });
    }

    const expected = call.route === "open" ? [open] : [open, call];
    for (const delayMs of [1000, 2000]) {
      await vi.advanceTimersByTimeAsync(delayMs - 1);
      expect(app.calls).toEqual(expected);
      expect(app.last().screen).toBe(call.route === "open" ? "loading" : "checking");
      expect(mainAction(app.last())).toBeUndefined();
      await vi.advanceTimersByTimeAsync(1);
      expected.push(call);
      expect(app.calls).toEqual(expected);
    }
    expect(app.last()).toMatchObject({ screen: "error", error: { status: 503, message: "Busy" } });
    expect(mainAction(app.last())).toBe("retry");
    await vi.advanceTimersByTimeAsync(5000);
    expect(app.calls).toEqual(expected);

    app.dispatch({ type: "retry" });
    await vi.advanceTimersByTimeAsync(0);
    expect(app.calls).toEqual([...expected, call.route === "report" ? report : open]);
    if (call.route === "submit") {
      expect(app.deps.widget.reset).toHaveBeenCalledOnce();
      app.emit({ type: "token", token: "fresh" });
      expect(app.calls.at(-1)).toEqual({ ...submit, token: "fresh" });
    }
  });

  it("starts a new retry budget after manual retry and after a successful open", async () => {
    const app = setup({
      open: [busy, busy, busy, busy, busy, ok(presented)],
      submit: [busy, busy, ok({ result: "approved" })],
    });
    await vi.advanceTimersByTimeAsync(3000);
    app.dispatch({ type: "retry" });
    await vi.advanceTimersByTimeAsync(3000);
    expect(app.last().screen).toBe("challenge");
    app.emit({ type: "token", token: "first" });
    await vi.advanceTimersByTimeAsync(3000);
    expect(app.last().screen).toBe("passed");
  });

  it("gives open both retries after a busy submit ends in a conflict", async () => {
    const conflict = { ok: false, status: 409, code: "conflict", message: "Conflict" } as const;
    const app = setup({
      open: [ok(presented), busy, busy, ok(presented)],
      submit: [busy, conflict],
    });
    await vi.advanceTimersByTimeAsync(0);
    app.emit({ type: "token", token: "first" });
    await vi.advanceTimersByTimeAsync(1000);
    expect(app.calls).toEqual([open, submit, submit, open]);
    await vi.advanceTimersByTimeAsync(1000);
    expect(app.calls).toEqual([open, submit, submit, open, open]);
    await vi.advanceTimersByTimeAsync(1999);
    expect(app.last().screen).toBe("loading");
    await vi.advanceTimersByTimeAsync(1);
    expect(app.calls).toEqual([open, submit, submit, open, open, open]);
    expect(app.last().screen).toBe("challenge");
  });

  it("ignores a pending retry when the page has moved on", async () => {
    const app = setup({ open: [busy, ok(presented)] });
    await vi.advanceTimersByTimeAsync(0);
    expect(app.last().screen).toBe("loading");
    app.dispatch({ type: "response", call: open, response: ok({ state: "closed", result: "expired" }), sentMs: 0, nowMs: 0 });
    await vi.advanceTimersByTimeAsync(1000);
    expect(app.calls).toEqual([open]);
    expect(app.last().screen).toBe("result");
  });
});

it("offers one retry after 30 seconds without a ready widget and reports after 30 more", async () => {
  const app = setup({ open: [ok(patient)], report: [ok({ result: "queued" })] }, false);
  await vi.advanceTimersByTimeAsync(29_999);
  expect(mainAction(app.last())).toBeUndefined();
  await vi.advanceTimersByTimeAsync(1);
  expect(app.last().screen).toBe("challenge");
  expect(mainAction(app.last())).toBe("retry");
  await vi.advanceTimersByTimeAsync(40_000);
  expect(app.calls).toEqual([{ route: "open" }]);

  app.dispatch({ type: "retry" });
  app.dispatch({ type: "retry" });
  expect(app.deps.widget.retry).toHaveBeenCalledOnce();
  expect(mainAction(app.last())).toBeUndefined();
  await vi.advanceTimersByTimeAsync(29_999);
  expect(app.calls).toEqual([{ route: "open" }]);
  await vi.advanceTimersByTimeAsync(1);
  expect(app.calls[1]).toEqual({ route: "report", attempt: 1, code: "widget_timeout", phase: "load", priorCode: "widget_timeout" });
  expect(app.last()).toMatchObject({ screen: "result", result: "queued", isClientFail: true });
});

it("does not report when the widget is ready in time", async () => {
  const app = setup({ open: [ok(patient)] });
  await vi.advanceTimersByTimeAsync(40_000);
  expect(app.calls).toEqual([{ route: "open" }]);
  expect(mainAction(app.last())).toBeUndefined();
  expect(app.last().screen).toBe("challenge");
});

it("closes the app 1.5 seconds after passing", async () => {
  const app = setup({ open: [ok(presented)], submit: [ok({ result: "processing" })] });
  await vi.advanceTimersByTimeAsync(0);
  app.emit({ type: "token", token: "t" });
  await vi.advanceTimersByTimeAsync(1_499);
  expect(app.last().screen).toBe("passed");
  expect(app.deps.close).not.toHaveBeenCalled();

  await vi.advanceTimersByTimeAsync(1);
  expect(app.deps.close).toHaveBeenCalledOnce();
  vi.mocked(app.deps.show).mockClear();
  await vi.advanceTimersByTimeAsync(5000);
  expect(app.deps.show).not.toHaveBeenCalled();
});

it("opens again when the countdown reaches zero and shows the returned result", async () => {
  const app = setup({ open: [ok(presented), ok({ state: "closed", result: "expired" })] });
  await vi.advanceTimersByTimeAsync(29_000);
  expect(app.calls).toHaveLength(1);

  await vi.advanceTimersByTimeAsync(1_000);
  expect(app.calls).toEqual([{ route: "open" }, { route: "open" }]);
  expect(app.last()).toMatchObject({ screen: "result", result: "expired" });
  await vi.advanceTimersByTimeAsync(10_000);
  expect(app.calls).toHaveLength(2);
});

it.each([
  ["expired", 60_000, ok({ state: "closed", result: "expired" }), { screen: "result", result: "expired" }],
  ["still open", 60_000, ok(patient), { screen: "challenge", session: { deadlineMs: 261_000 } }],
] as const)("checks a session again that ran out while the first response was held back: %s", async (_name, heldMs, second, want) => {
  const app = setup({ open: [ok(presented), second] });
  // The page was suspended after the request went out, so the response is handled late.
  vi.setSystemTime(heldMs);
  await vi.advanceTimersByTimeAsync(0);
  expect(app.last()).toMatchObject({ screen: "challenge", nowMs: heldMs, session: { deadlineMs: 30_000 } });
  await vi.advanceTimersByTimeAsync(1_000);
  expect(app.calls).toEqual([{ route: "open" }, { route: "open" }]);
  expect(app.last()).toMatchObject(want);
});

it("resets the widget for the next attempt", async () => {
  const app = setup({ open: [ok(presented)], submit: [ok({ result: "retry", attempt: 2 })] });
  await vi.advanceTimersByTimeAsync(0);
  app.emit({ type: "token", token: "t" });
  await vi.advanceTimersByTimeAsync(0);
  expect(app.deps.widget.reset).toHaveBeenCalledOnce();
  expect(app.last()).toMatchObject({ screen: "challenge", session: { attempt: 2 } });
});

it.each([
  { call: { route: "open" } as Call, body: {} },
  { call: { route: "submit", attempt: 2, token: "t" } as Call, body: { attempt: 2, payload: { token: "t" } } },
  {
    call: { route: "report", attempt: 1, code: "110100", phase: "challenge" } as Call,
    body: { attempt: 1, code: "110100", phase: "challenge" },
  },
  {
    call: { route: "report", attempt: 1, code: "110100", phase: "challenge", priorCode: "load_error" } as Call,
    body: { attempt: 1, code: "110100", phase: "challenge", prior_code: "load_error" },
  },
])("sends the $call.route body", ({ call, body }) => {
  expect(JSON.parse(JSON.stringify(requestBody(call, null)))).toStrictEqual(body);
  expect(requestBody(call, "")).toEqual(body);
  expect(requestBody(call, "abc.def")).toEqual({ ...body, ticket: "abc.def" });
});

function stubTurnstile() {
  const calls: Parameters<Turnstile["render"]>[] = [];
  const turnstile: Turnstile = {
    render: (container, options) => {
      calls.push([container, options]);
      return `w${calls.length}`;
    },
    reset: vi.fn(),
  };
  return { turnstile, calls };
}

function runWithTurnstile(responses: Parameters<typeof setup>[0], load: () => Promise<Turnstile>) {
  const calls: Call[] = [];
  const states: State[] = [];
  const dispatch = run({
    send: async (call) => {
      calls.push(call);
      return responses[call.route]!.shift()!;
    },
    widget: createWidget({ box: {} as HTMLElement, language: () => "en", theme: () => "light", load }),
    show: (state) => states.push(state),
    close: vi.fn(),
    isInTelegram: true,
  });
  return { calls, dispatch, last: () => states.at(-1)! };
}

it("resets a rendered but silent widget on retry and reports widget_timeout", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  const app = runWithTurnstile({ open: [ok(patient)], report: [ok({ result: "declined" })] }, async () => turnstile);
  await vi.advanceTimersByTimeAsync(30_000);
  app.dispatch({ type: "retry" });
  expect(turnstile.reset).toHaveBeenCalledExactlyOnceWith("w1");
  expect(renders).toHaveLength(1);
  await vi.advanceTimersByTimeAsync(30_000);
  expect(app.calls[1]).toEqual({ route: "report", attempt: 1, code: "widget_timeout", phase: "load", priorCode: "widget_timeout" });
});

it.each(["interactive", "token"])("returns to the normal flow when an %s callback arrives while retry is offered", async (kind) => {
  const { turnstile, calls: renders } = stubTurnstile();
  const app = runWithTurnstile({ open: [ok(patient)], submit: [ok({ result: "queued" })] }, async () => turnstile);
  await vi.advanceTimersByTimeAsync(30_000);
  expect(mainAction(app.last())).toBe("retry");
  if (kind === "token") {
    renders[0]![1].callback("late");
    expect(app.calls.at(-1)).toEqual({ route: "submit", attempt: 1, token: "late" });
  } else {
    renders[0]![1]["before-interactive-callback"]();
    expect(app.last().screen).toBe("challenge");
  }
  expect(mainAction(app.last())).toBeUndefined();
  app.dispatch({ type: "retry" });
  expect(turnstile.reset).not.toHaveBeenCalled();
});

it("treats the first Turnstile callback as loaded", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  const app = runWithTurnstile({ open: [ok({ ...presented, remaining_sec: 60 })] }, async () => turnstile);
  await vi.advanceTimersByTimeAsync(0);
  renders[0]![1]["before-interactive-callback"]();
  await vi.advanceTimersByTimeAsync(40_000);
  expect(app.calls).toEqual([{ route: "open" }]);
  expect(mainAction(app.last())).toBeUndefined();
});

it("resets once for the next attempt when Turnstile issues a token without an interactive challenge", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  const app = runWithTurnstile(
    { open: [ok({ ...presented, remaining_sec: 60 })], submit: [ok({ result: "retry", attempt: 2 })] },
    async () => turnstile,
  );
  await vi.advanceTimersByTimeAsync(0);
  renders[0]![1].callback("t1");
  await vi.advanceTimersByTimeAsync(0);
  expect(app.calls).toEqual([{ route: "open" }, { route: "submit", attempt: 1, token: "t1" }]);
  expect(turnstile.reset).toHaveBeenCalledExactlyOnceWith("w1");
  expect(app.last()).toMatchObject({ screen: "challenge", session: { attempt: 2 } });
});

it.each([
  { cause: "another attempt", elapsedMs: 31_000, attempt: 2 },
  { cause: "an interactive error", elapsedMs: 5_000, attempt: 1 },
])("allows 30 seconds and one more retry after a reset for $cause", async ({ elapsedMs, attempt }) => {
  const { turnstile, calls: renders } = stubTurnstile();
  const app = runWithTurnstile({
    open: [ok(patient)],
    submit: [ok({ result: "retry", attempt: 2 })],
    report: [ok({ result: "queued" })],
  }, async () => turnstile);
  await vi.advanceTimersByTimeAsync(0);
  const options = renders[0]![1];
  options["before-interactive-callback"]();
  await vi.advanceTimersByTimeAsync(elapsedMs);
  if (attempt === 2) {
    options.callback("first");
  } else {
    options["error-callback"]("200500");
  }
  await vi.advanceTimersByTimeAsync(29_999);
  expect(turnstile.reset).toHaveBeenCalledOnce();
  expect(app.calls.some(call => call.route === "report")).toBe(false);
  await vi.advanceTimersByTimeAsync(1);
  expect(mainAction(app.last())).toBe("retry");
  app.dispatch({ type: "retry" });
  await vi.advanceTimersByTimeAsync(30_000);
  const priorCode = attempt === 2 ? "widget_timeout" : "200500";
  expect(app.calls.at(-1)).toEqual({ route: "report", attempt, code: "widget_timeout", phase: "load", priorCode });
});

it("keeps a reset widget interactive past the load deadline", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  const app = runWithTurnstile({
    open: [ok(patient)],
    submit: [ok({ result: "retry", attempt: 2 }), ok({ result: "approved" })],
    report: [ok({ result: "queued" })],
  }, async () => turnstile);
  await vi.advanceTimersByTimeAsync(0);
  const options = renders[0]![1];
  options.callback("first");
  await vi.advanceTimersByTimeAsync(29_999);
  expect(app.last().widget).toBe("loading");
  options["before-interactive-callback"]();
  await vi.advanceTimersByTimeAsync(10_000);
  expect(app.calls.map(call => call.route)).toEqual(["open", "submit"]);
  options.callback("second");
  expect(app.calls.at(-1)).toEqual({ route: "submit", attempt: 2, token: "second" });
});

it("reports a silent reset after a timed-out submit and manual reopen", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  const calls: Call[] = [];
  const states: State[] = [];
  vi.stubGlobal("fetch", (_: string, { signal }: RequestInit) => new Promise((_, reject) => {
    signal?.addEventListener("abort", () => reject(new Error("aborted")));
  }));
  try {
    const dispatch = run({
      send: async call => {
        calls.push(call);
        if (call.route === "submit") {
          return request("POST", "/api/v1/guard/submit", requestBody(call, null));
        }
        return call.route === "open" ? ok(patient) : ok({ result: "queued" });
      },
      widget: createWidget({ box: {} as HTMLElement, language: () => "en", theme: () => "light", load: async () => turnstile }),
      show: state => states.push(state),
      close: vi.fn(),
      isInTelegram: true,
    });
    await vi.advanceTimersByTimeAsync(0);
    renders[0]![1].callback("first");
    await vi.advanceTimersByTimeAsync(20_000);
    expect(mainAction(states.at(-1)!)).toBe("retry");
    dispatch({ type: "retry" });
    await vi.advanceTimersByTimeAsync(29_999);
    expect(calls.map(call => call.route)).toEqual(["open", "submit", "open"]);
    expect(turnstile.reset).toHaveBeenCalledOnce();
    await vi.advanceTimersByTimeAsync(1);
    dispatch({ type: "retry" });
    await vi.advanceTimersByTimeAsync(30_000);
    expect(calls[3]).toEqual({ route: "report", attempt: 1, code: "widget_timeout", phase: "load", priorCode: "widget_timeout" });
  } finally {
    vi.unstubAllGlobals();
  }
});

it.each([
  { name: "the result is shown", response: ok({ state: "closed", result: "expired" }), screen: "result" },
  { name: "the session is gone", response: { ok: false, status: 404, code: "not_found", message: "" } as APIResult<unknown>, screen: "error" },
])("drops a render still waiting for the script once $name", async ({ response, screen }) => {
  const stop = vi.fn();
  vi.stubGlobal("window", { stop });
  const { turnstile, calls: renders } = stubTurnstile();
  let loaded: (value: Turnstile) => void = () => {};
  const app = runWithTurnstile(
    { open: [ok({ ...presented, remaining_sec: 2 }), response] },
    () => new Promise((resolve) => { loaded = resolve; }),
  );
  await vi.advanceTimersByTimeAsync(2_000);
  expect(app.last().screen).toBe(screen);
  expect(stop).toHaveBeenCalledOnce();

  loaded(turnstile);
  await vi.advanceTimersByTimeAsync(0);
  expect(renders).toHaveLength(0);
});

it("renders once for requests queued while the script loads", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  let loaded: (value: Turnstile) => void = () => {};
  const widget = createWidget({ box: {} as HTMLElement, language: () => "en", theme: () => "dark", load: () => new Promise((resolve) => { loaded = resolve; }) });
  widget.render({ ...site, cdata: "first" }, () => {});
  widget.render({ ...site, cdata: "second" }, () => {});
  loaded(turnstile);
  await vi.advanceTimersByTimeAsync(0);
  expect(renders.map(([, options]) => [options.cData, options.theme])).toEqual([["second", "dark"]]);
});

it("sends one submit when a second token arrives before the first response", async () => {
  let settle: (response: APIResult<unknown>) => void = () => {};
  const calls: Call[] = [];
  let emit: (event: WidgetEvent) => void = () => {};
  run({
    send: (call) => {
      calls.push(call);
      return call.route === "open" ? Promise.resolve(ok(presented)) : new Promise((resolve) => { settle = resolve; });
    },
    widget: { render: (_site, onEvent) => { emit = onEvent; onEvent({ type: "widget-ready" }); }, reset: vi.fn(), retry: vi.fn(), drop: vi.fn(), isScriptLoaded: () => true },
    show: () => {},
    close: vi.fn(),
    isInTelegram: true,
  });
  await vi.advanceTimersByTimeAsync(0);
  emit({ type: "token", token: "t1" });
  emit({ type: "token", token: "t2" });
  settle(ok({ result: "declined" }));
  await vi.advanceTimersByTimeAsync(0);
  expect(calls).toEqual([{ route: "open" }, { route: "submit", attempt: 1, token: "t1" }]);
});

it("sends one report when Turnstile fails while the timeout report is in flight", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  const calls: Call[] = [];
  let settle: (response: APIResult<unknown>) => void = () => {};
  const dispatch = run({
    send: (call) => {
      calls.push(call);
      return call.route === "open"
        ? Promise.resolve(ok(patient))
        : new Promise((resolve) => { settle = resolve; });
    },
    widget: createWidget({ box: {} as HTMLElement, language: () => "en", theme: () => "light", load: async () => turnstile }),
    show: () => {},
    close: vi.fn(),
    isInTelegram: true,
  });
  await vi.advanceTimersByTimeAsync(30_000);
  dispatch({ type: "retry" });
  await vi.advanceTimersByTimeAsync(30_000);
  const options = renders[0]![1];
  options["unsupported-callback"]();
  options["error-callback"]("300010");
  options["error-callback"]("300010");
  settle(ok({ result: "queued" }));
  await vi.advanceTimersByTimeAsync(0);
  expect(calls).toEqual([{ route: "open" }, { route: "report", attempt: 1, code: "widget_timeout", phase: "load", priorCode: "widget_timeout" }]);
  expect(turnstile.reset).toHaveBeenCalledOnce();
});

it("does not render a widget whose script arrives while the report is in flight", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  let loaded: (value: Turnstile) => void = () => {};
  const calls: Call[] = [];
  vi.stubGlobal("window", { stop: vi.fn() });
  const dispatch = run({
    send: (call) => {
      calls.push(call);
      return call.route === "open" ? Promise.resolve(ok(patient)) : new Promise(() => {});
    },
    widget: createWidget({
      box: {} as HTMLElement,
      language: () => "en",
      theme: () => "light",
      load: () => new Promise((resolve) => { loaded = resolve; }),
    }),
    show: () => {},
    close: vi.fn(),
    isInTelegram: true,
  });
  await vi.advanceTimersByTimeAsync(30_000);
  dispatch({ type: "retry" });
  await vi.advanceTimersByTimeAsync(30_000);
  expect(calls.at(-1)).toMatchObject({ route: "report", code: "script_timeout" });

  loaded(turnstile);
  await vi.advanceTimersByTimeAsync(0);
  expect(renders).toHaveLength(0);
});

it("ignores a widget failure while the expiry re-open is in flight", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  const calls: Call[] = [];
  run({
    send: (call) => {
      calls.push(call);
      return calls.length === 1 ? Promise.resolve(ok({ ...presented, remaining_sec: 2 })) : new Promise(() => {});
    },
    widget: createWidget({ box: {} as HTMLElement, language: () => "en", theme: () => "light", load: async () => turnstile }),
    show: () => {},
    close: vi.fn(),
    isInTelegram: true,
  });
  await vi.advanceTimersByTimeAsync(2_000);
  expect(calls).toEqual([{ route: "open" }, { route: "open" }]);

  renders[0]![1]["unsupported-callback"]();
  await vi.advanceTimersByTimeAsync(0);
  expect(calls).toEqual([{ route: "open" }, { route: "open" }]);
});

it("loads the script again on request after a load error, without reporting", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  const load = vi.fn<() => Promise<Turnstile>>()
    .mockRejectedValueOnce(new Error("network"))
    .mockResolvedValueOnce(turnstile);
  const app = runWithTurnstile({ open: [ok({ ...presented, remaining_sec: 60 })] }, load);
  await vi.advanceTimersByTimeAsync(0);
  expect(load).toHaveBeenCalledTimes(1);
  expect(mainAction(app.last())).toBe("retry");
  app.dispatch({ type: "retry" });
  await vi.advanceTimersByTimeAsync(0);
  expect(load).toHaveBeenCalledTimes(2);
  expect(renders).toHaveLength(1);
  expect(app.calls).toEqual([{ route: "open" }]);
});

it("reports once with phase load after a second load error", async () => {
  const load = vi.fn<() => Promise<Turnstile>>().mockRejectedValue(new Error("network"));
  const app = runWithTurnstile(
    { open: [ok({ ...presented, remaining_sec: 60 })], report: [ok({ result: "queued" })] },
    load,
  );
  await vi.advanceTimersByTimeAsync(20_000);
  expect(app.calls).toEqual([{ route: "open" }]);
  app.dispatch({ type: "retry" });
  await vi.advanceTimersByTimeAsync(20_000);
  expect(load).toHaveBeenCalledTimes(2);
  expect(app.calls).toEqual([{ route: "open" }, { route: "report", attempt: 1, code: "load_error", phase: "load", priorCode: "load_error" }]);
});

describe("when render throws", () => {
  function runThrowing(throws: number) {
    const { turnstile } = stubTurnstile();
    const render = vi.spyOn(turnstile, "render");
    for (let i = 0; i < throws; i++) {
      render.mockImplementationOnce(() => { throw new Error("render"); });
    }
    const app = runWithTurnstile(
      { open: [ok({ ...presented, remaining_sec: 60 })], report: [ok({ result: "queued" })] }, async () => turnstile);
    return { app, render };
  }

  it("draws again by itself after the first time", async () => {
    const { app, render } = runThrowing(1);
    await vi.advanceTimersByTimeAsync(0);
    expect(render).toHaveBeenCalledTimes(2);
    expect(mainAction(app.last())).toBeUndefined();
    expect(app.calls).toEqual([{ route: "open" }]);
  });

  it("reports the second time", async () => {
    const { app, render } = runThrowing(2);
    await vi.advanceTimersByTimeAsync(0);
    expect(render).toHaveBeenCalledTimes(2);
    expect(app.calls).toEqual([{ route: "open" }, { route: "report", attempt: 1, code: "load_error", phase: "load", priorCode: "load_error" }]);
  });
});

type FakeScript = { onload?: () => void; onerror?: () => void; remove: () => void; isRemoved?: boolean };

function stubDocument() {
  const scripts: FakeScript[] = [];
  const window: { turnstile?: Turnstile; stop?: () => void } = {};
  vi.stubGlobal("window", window);
  vi.stubGlobal("document", {
    createElement: () => {
      const script: FakeScript = { remove: () => { script.isRemoved = true; } };
      scripts.push(script);
      return script;
    },
    head: { append: () => {} },
  });
  return { scripts, window };
}

it("inserts a fresh script element for each failed load, whether it errors or loads without Turnstile", async () => {
  const { scripts, window } = stubDocument();
  try {
    const first = loadTurnstile();
    scripts[0]!.onerror!();
    await expect(first).rejects.toThrow();
    expect(scripts[0]!.isRemoved).toBe(true);

    const second = loadTurnstile();
    scripts[1]!.onload!();
    await expect(second).rejects.toThrow();
    expect(scripts[1]!.isRemoved).toBe(true);

    const third = loadTurnstile();
    window.turnstile = stubTurnstile().turnstile;
    scripts[2]!.onload!();
    await expect(third).resolves.toBe(window.turnstile);
    await expect(loadTurnstile()).resolves.toBe(window.turnstile);
    expect(scripts).toHaveLength(3);
  } finally {
    vi.unstubAllGlobals();
  }
});

it("loads a real second script when the first loads without Turnstile", async () => {
  const { scripts } = stubDocument();
  try {
    const calls: Call[] = [];
    const dispatch = run({
      send: async (call) => {
        calls.push(call);
        return ok({ ...presented, remaining_sec: 60 });
      },
      widget: createWidget({ box: {} as HTMLElement, language: () => "en", theme: () => "light" }),
      show: () => {},
      close: vi.fn(),
      isInTelegram: true,
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(scripts).toHaveLength(1);

    scripts[0]!.onload!();
    await vi.advanceTimersByTimeAsync(0);
    dispatch({ type: "retry" });
    await vi.advanceTimersByTimeAsync(0);
    expect(scripts).toHaveLength(2);
    expect(calls).toEqual([{ route: "open" }]);
  } finally {
    vi.unstubAllGlobals();
  }
});

it("gives the retry a full wait when the first script fails late and the second hangs", async () => {
  vi.stubGlobal("window", { stop: vi.fn() });
  const load = vi.fn<() => Promise<Turnstile>>()
    .mockImplementationOnce(() => new Promise((_, reject) => setTimeout(() => reject(new Error("network")), 29_000)))
    .mockImplementation(() => new Promise(() => {}));
  const app = runWithTurnstile({ open: [ok(patient)], report: [ok({ result: "queued" })] }, load);
  await vi.advanceTimersByTimeAsync(29_000);
  expect(mainAction(app.last())).toBe("retry");
  app.dispatch({ type: "retry" });
  await vi.advanceTimersByTimeAsync(29_999);
  expect(load).toHaveBeenCalledTimes(2);
  expect(app.calls).toEqual([{ route: "open" }]);

  await vi.advanceTimersByTimeAsync(1);
  const report = { route: "report", attempt: 1, code: "script_timeout", phase: "load", priorCode: "load_error" };
  expect(app.calls).toEqual([{ route: "open" }, report]);
  await vi.advanceTimersByTimeAsync(40_000);
  expect(app.calls).toHaveLength(2);
});

describe("retry while the script request is pending", () => {
  function setupPending() {
    const { turnstile, calls: renders } = stubTurnstile();
    const { scripts, window } = stubDocument();
    const stop = vi.fn(() => scripts.at(-1)!.onerror!());
    window.stop = stop;
    const calls: Call[] = [];
    const states: State[] = [];
    const dispatch = run({
      send: async (call) => {
        calls.push(call);
        return call.route === "open" ? ok(patient) : ok({ result: "queued" });
      },
      widget: createWidget({ box: {} as HTMLElement, language: () => "en", theme: () => "light" }),
      show: (state) => states.push(state),
      close: vi.fn(),
      isInTelegram: true,
    });
    const finishLoad = (index: number) => {
      window.turnstile = turnstile;
      scripts[index]!.onload!();
    };
    return { calls, dispatch, finishLoad, last: () => states.at(-1)!, renders, scripts, stop };
  }

  it("cancels the request, loads again and does not count the canceled load", async () => {
    const app = setupPending();
    await vi.advanceTimersByTimeAsync(30_000);
    expect(app.scripts).toHaveLength(1);
    app.dispatch({ type: "retry" });
    await vi.advanceTimersByTimeAsync(0);
    expect(app.stop).toHaveBeenCalledOnce();
    expect(app.scripts).toHaveLength(2);

    expect(app.calls).toEqual([{ route: "open" }]);

    // The retry was used, so a load that fails now is reported.
    app.scripts[1]!.onerror!();
    await vi.advanceTimersByTimeAsync(0);
    expect(app.calls[1]).toEqual({
      route: "report", attempt: 1, code: "load_error", phase: "load", priorCode: "script_timeout",
    });
    expect(app.stop).toHaveBeenCalledOnce();
  });

  it("renders once when both the old and the new load succeed", async () => {
    const app = setupPending();
    app.stop.mockImplementation(() => {});
    await vi.advanceTimersByTimeAsync(30_000);
    app.dispatch({ type: "retry" });
    app.finishLoad(0);
    await vi.advanceTimersByTimeAsync(0);
    app.finishLoad(1);
    await vi.advanceTimersByTimeAsync(0);
    expect(app.renders).toHaveLength(1);
  });

  it("does not cancel anything after a load has failed", async () => {
    const app = setupPending();
    await vi.advanceTimersByTimeAsync(0);
    app.scripts[0]!.onerror!();
    await vi.advanceTimersByTimeAsync(0);
    app.dispatch({ type: "retry" });
    await vi.advanceTimersByTimeAsync(0);
    expect(app.scripts).toHaveLength(2);
    expect(app.stop).not.toHaveBeenCalled();
  });

  it("keeps offering the retry when the slow load fails in the end", async () => {
    const app = setupPending();
    await vi.advanceTimersByTimeAsync(30_000);
    app.scripts[0]!.onerror!();
    await vi.advanceTimersByTimeAsync(0);
    expect(app.scripts).toHaveLength(1);
    expect(mainAction(app.last())).toBe("retry");
    app.dispatch({ type: "retry" });
    await vi.advanceTimersByTimeAsync(0);
    expect(app.scripts).toHaveLength(2);

    app.finishLoad(1);
    await vi.advanceTimersByTimeAsync(0);
    app.renders[0]![1]["before-interactive-callback"]();
    expect(mainAction(app.last())).toBeUndefined();
    expect(app.calls).toEqual([{ route: "open" }]);
  });
});

it("reports the timeout as the first failure when the slow load and the retry both fail", async () => {
  vi.stubGlobal("window", { stop: vi.fn() });
  const rejects: (() => void)[] = [];
  const load = () => new Promise<Turnstile>((_, reject) => { rejects.push(() => reject(new Error("network"))); });
  const app = runWithTurnstile({ open: [ok(patient)], report: [ok({ result: "queued" })] }, load);
  await vi.advanceTimersByTimeAsync(30_000);
  rejects[0]!();
  await vi.advanceTimersByTimeAsync(0);
  app.dispatch({ type: "retry" });
  rejects[1]!();
  await vi.advanceTimersByTimeAsync(0);
  expect(app.calls).toEqual([
    { route: "open" }, { route: "report", attempt: 1, code: "load_error", phase: "load", priorCode: "script_timeout" },
  ]);
});

describe("when the whole connection is down", () => {
  const offline: APIResult<unknown> = { ok: false, status: 0, code: "network", message: "" };

  function runOffline(open: APIResult<unknown>[], report: APIResult<unknown>[]) {
    const { turnstile, calls: renders } = stubTurnstile();
    const network = { isUp: false };
    const load = vi.fn(async () => {
      if (!network.isUp) {
        throw new Error("network");
      }
      return turnstile;
    });
    return { app: runWithTurnstile({ open, report }, load), load, network, renders };
  }

  it("verifies again once it is back, even if the retry came too early", async () => {
    const { app, network, renders } = runOffline([ok(patient), ok(patient)], [offline]);
    await vi.advanceTimersByTimeAsync(0);
    app.dispatch({ type: "retry" });
    await vi.advanceTimersByTimeAsync(0);
    expect(app.calls.map((call) => call.route)).toEqual(["open", "report"]);
    expect(mainAction(app.last())).toBe("retry");

    network.isUp = true;
    app.dispatch({ type: "retry" });
    await vi.advanceTimersByTimeAsync(0);
    expect(app.calls.map((call) => call.route)).toEqual(["open", "report", "open"]);
    expect(renders).toHaveLength(1);
    expect(app.last().screen).toBe("challenge");
  });

  it("loads the script anew if the last request still hangs", async () => {
    const stop = vi.fn();
    vi.stubGlobal("window", { stop });
    const { turnstile, calls: renders } = stubTurnstile();
    const load = vi.fn<() => Promise<Turnstile>>()
      .mockRejectedValueOnce(new Error("network"))
      .mockImplementationOnce(() => new Promise(() => {}))
      .mockResolvedValue(turnstile);
    const app = runWithTurnstile({ open: [ok(patient), ok(patient)], report: [offline] }, load);
    await vi.advanceTimersByTimeAsync(0);
    app.dispatch({ type: "retry" });
    await vi.advanceTimersByTimeAsync(30_000);
    expect(app.calls.at(-1)).toMatchObject({ route: "report", code: "script_timeout" });
    expect(stop).toHaveBeenCalledOnce();

    app.dispatch({ type: "retry" });
    await vi.advanceTimersByTimeAsync(0);
    expect(load).toHaveBeenCalledTimes(3);
    expect(renders).toHaveLength(1);
  });

  it("gives the widget its whole error budget again", async () => {
    const { turnstile, calls: renders } = stubTurnstile();
    vi.spyOn(turnstile, "render")
      .mockImplementationOnce(() => { throw new Error("render"); })
      .mockImplementationOnce(() => { throw new Error("render"); });
    const app = runWithTurnstile({ open: [ok(patient), ok(patient)], report: [offline] }, async () => turnstile);
    await vi.advanceTimersByTimeAsync(0);
    expect(app.calls.at(-1)).toMatchObject({ route: "report", code: "load_error" });
    app.dispatch({ type: "retry" });
    await vi.advanceTimersByTimeAsync(0);
    expect(renders).toHaveLength(1);
    renders[0]![1]["error-callback"]("300010");
    await vi.advanceTimersByTimeAsync(0);
    expect(app.calls.map((call) => call.route)).toEqual(["open", "report", "open"]);
  });

  it("still reports when only the script stays out of reach afterwards", async () => {
    const { app, load } = runOffline([ok(patient), ok(patient)], [offline, ok({ result: "queued" })]);
    await vi.advanceTimersByTimeAsync(0);
    for (let i = 0; i < 3; i++) {
      app.dispatch({ type: "retry" });
      await vi.advanceTimersByTimeAsync(0);
    }
    expect(load).toHaveBeenCalledTimes(4);
    expect(app.calls.map((call) => call.route)).toEqual(["open", "report", "open", "report"]);
    expect(app.calls.at(-1)).toMatchObject({ code: "load_error", priorCode: "load_error" });
    expect(app.last()).toMatchObject({ screen: "result", result: "queued" });
  });
});

it("does not reset the widget for a late error while the report is in flight", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  const dispatch = run({
    send: (call) => call.route === "open"
      ? Promise.resolve(ok(patient))
      : new Promise(() => {}),
    widget: createWidget({ box: {} as HTMLElement, language: () => "en", theme: () => "light", load: async () => turnstile }),
    show: () => {},
    close: vi.fn(),
    isInTelegram: true,
  });
  await vi.advanceTimersByTimeAsync(30_000);
  dispatch({ type: "retry" });
  await vi.advanceTimersByTimeAsync(30_000);
  renders[0]![1]["error-callback"]("300010");
  expect(turnstile.reset).toHaveBeenCalledOnce();
});

it("keeps the 30 second deadline when a silent widget errors and the reset never calls back", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  const app = runWithTurnstile({ open: [ok(patient)] }, async () => turnstile);
  await vi.advanceTimersByTimeAsync(29_000);
  renders[0]![1]["error-callback"]("200500");
  expect(turnstile.reset).toHaveBeenCalledExactlyOnceWith("w1");
  await vi.advanceTimersByTimeAsync(999);
  expect(mainAction(app.last())).toBeUndefined();
  await vi.advanceTimersByTimeAsync(1);
  expect(mainAction(app.last())).toBe("retry");
});

it("resets once after unsupported and reports once after the next error", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  const app = runWithTurnstile(
    { open: [ok({ ...presented, remaining_sec: 60 })], report: [ok({ result: "declined" })] },
    async () => turnstile,
  );
  await vi.advanceTimersByTimeAsync(0);
  const options = renders[0]![1];
  options["unsupported-callback"]();
  expect(turnstile.reset).toHaveBeenCalledExactlyOnceWith("w1");
  await vi.advanceTimersByTimeAsync(0);
  expect(app.calls).toEqual([{ route: "open" }]);

  options["error-callback"]("300010");
  await vi.advanceTimersByTimeAsync(0);
  expect(app.calls).toEqual([{ route: "open" }, { route: "report", attempt: 1, code: "300010", phase: "challenge", priorCode: "unsupported" }]);
  expect(turnstile.reset).toHaveBeenCalledExactlyOnceWith("w1");
});

it("tells Turnstile not to retry on its own", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  runWithTurnstile({ open: [ok({ ...presented, remaining_sec: 60 })] }, async () => turnstile);
  await vi.advanceTimersByTimeAsync(0);
  expect(renders[0]![1]).toMatchObject({ retry: "never", sitekey: site.site_key, action: "guard", cData: "abc" });
});

it("ignores a late error while the submit is in flight and still closes after processing", async () => {
  const { turnstile, calls: renders } = stubTurnstile();
  const calls: Call[] = [];
  const close = vi.fn();
  let settle: (response: APIResult<unknown>) => void = () => {};
  run({
    send: (call) => {
      calls.push(call);
      return call.route === "open"
        ? Promise.resolve(ok({ ...presented, remaining_sec: 60 }))
        : new Promise((resolve) => { settle = resolve; });
    },
    widget: createWidget({ box: {} as HTMLElement, language: () => "en", theme: () => "light", load: async () => turnstile }),
    show: () => {},
    close,
    isInTelegram: true,
  });
  await vi.advanceTimersByTimeAsync(0);
  const options = renders[0]![1];
  options.callback("t1");
  options["error-callback"]("300010");
  expect(turnstile.reset).not.toHaveBeenCalled();

  settle(ok({ result: "processing" }));
  await vi.advanceTimersByTimeAsync(1_500);
  expect(calls).toEqual([{ route: "open" }, { route: "submit", attempt: 1, token: "t1" }]);
  expect(turnstile.reset).not.toHaveBeenCalled();
  expect(close).toHaveBeenCalledOnce();
});

describe("saved language", () => {
  beforeEach(() => vi.stubGlobal("navigator", { language: "en-US" }));
  afterEach(() => {
    setLanguagePreference("");
    vi.unstubAllGlobals();
  });

  function openWith(savedLanguage: string) {
    const { turnstile, calls: renders } = stubTurnstile();
    const shown: [State["screen"], string][] = [];
    run({
      send: async (call) => call.route === "open"
        ? ok({ ...presented, remaining_sec: 60, language: savedLanguage })
        : ok({ result: "retry", attempt: 2 }),
      widget: createWidget({ box: {} as HTMLElement, language, theme: () => "light", load: async () => turnstile }),
      show: (state) => shown.push([state.screen, language()]),
      close: vi.fn(),
      isInTelegram: true,
    });
    return { renders, shown };
  }

  it("switches the page and the widget to the saved language once open returns", async () => {
    const app = openWith("zh");
    expect(app.shown).toEqual([["loading", "en"]]);

    await vi.advanceTimersByTimeAsync(0);
    expect(app.shown.at(-1)).toEqual(["challenge", "zh"]);
    expect(app.renders[0]![1].language).toBe("zh-cn");

    app.renders[0]![1].callback("t1");
    await vi.advanceTimersByTimeAsync(0);
    expect(app.shown.at(-1)).toEqual(["challenge", "zh"]);
    expect(language()).toBe("zh");
  });

  it("keeps the Telegram language when no language is saved", async () => {
    const app = openWith("");
    await vi.advanceTimersByTimeAsync(0);
    expect(app.shown.at(-1)).toEqual(["challenge", "en"]);
    expect(app.renders[0]![1].language).toBe("en");
  });
});

it("reports instead of verifying when the page is not in Telegram", async () => {
  const app = setup({ open: [ok(presented)], report: [ok({ result: "declined" })] }, true, false);
  await vi.advanceTimersByTimeAsync(0);
  expect(app.deps.widget.render).not.toHaveBeenCalled();
  expect(app.calls).toEqual([{ route: "open" }, { route: "report", attempt: 1, code: "not_in_telegram", phase: "load" }]);
  expect(app.last()).toMatchObject({ screen: "result", result: "declined", isClientFail: true });
});

describe("isInTelegram", () => {
  const windows = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36";
  const page = (extra: object) => {
    const win = { external: {}, navigator: { userAgent: "Mozilla/5.0 (Linux; Android 16; K) Chrome/143.0.0.0" }, ...extra } as unknown as Window & { parent: unknown };
    win.parent ??= win;
    return win;
  };

  it.each([
    ["a client bridge", { TelegramWebviewProxy: {} }],
    ["a legacy client bridge", { external: { notify: () => {} } }],
    ["a web client frame", { parent: {} }],
    ["a web client frame in Safari", { parent: {}, external: undefined }],
    ["a client bridge on Windows", { TelegramWebviewProxy: {}, navigator: { userAgent: `${windows} Edg/140.0.0.0` } }],
    ["a legacy client bridge on Windows", { external: { notify: () => {} }, navigator: { userAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/70.0.3538.102 Safari/537.36 Edge/18.19045" } }],
    ["a web client frame in Chrome on Windows", { parent: {}, navigator: { userAgent: windows } }],
  ])("accepts a page with %s", (_name, extra) => {
    expect(isInTelegram(page(extra))).toBe(true);
  });

  it.each([
    ["", {}],
    [" in Safari", { external: undefined }],
    [" in Edge on Windows", { navigator: { userAgent: `${windows} Edg/140.0.0.0` } }],
    [" with a fake bridge in Chrome on Windows", { TelegramWebviewProxy: {}, navigator: { userAgent: windows } }],
  ])("rejects a plain browser tab%s", (_name, extra) => {
    expect(isInTelegram(page(extra))).toBe(false);
  });
});

describe("preload", () => {
  function preloading() {
    const loads: { resolve: (turnstile: Turnstile) => void; reject: () => void }[] = [];
    const turnstile = { render: vi.fn(() => "id"), reset: vi.fn() };
    const widget = createWidget({
      box: {} as HTMLElement, language: () => "en", theme: () => "light",
      load: () => new Promise((resolve, reject) => { loads.push({ resolve, reject: () => reject(new Error("load")) }); }),
    });
    widget.preload();
    return { loads, turnstile, widget, onEvent: vi.fn() };
  }

  it("draws once when the script arrives after render", async () => {
    const { loads, turnstile, widget, onEvent } = preloading();
    widget.render(site, onEvent);
    loads[0]!.resolve(turnstile);
    await vi.advanceTimersByTimeAsync(0);
    expect(loads).toHaveLength(1);
    expect(turnstile.render).toHaveBeenCalledOnce();
  });

  it("draws at once when the script arrived before render", async () => {
    const { loads, turnstile, widget, onEvent } = preloading();
    loads[0]!.resolve(turnstile);
    await vi.advanceTimersByTimeAsync(0);
    expect(turnstile.render).not.toHaveBeenCalled();
    expect(widget.isScriptLoaded()).toBe(true);
    widget.render(site, onEvent);
    expect(turnstile.render).toHaveBeenCalledOnce();
  });

  it("loads again without counting a failure that came before render", async () => {
    const { loads, turnstile, widget, onEvent } = preloading();
    loads[0]!.reject();
    await vi.advanceTimersByTimeAsync(0);
    widget.render(site, onEvent);
    loads[1]!.resolve(turnstile);
    await vi.advanceTimersByTimeAsync(0);
    expect(onEvent).not.toHaveBeenCalled();
    expect(turnstile.render).toHaveBeenCalledOnce();
  });

  it("draws nothing and leaves the rest of the page alone when the session is already over", async () => {
    const stop = vi.fn();
    vi.stubGlobal("window", { stop });
    const { loads, turnstile, widget } = preloading();
    widget.drop();
    expect(stop).not.toHaveBeenCalled();
    loads[0]!.resolve(turnstile);
    await vi.advanceTimersByTimeAsync(0);
    expect(turnstile.render).not.toHaveBeenCalled();
  });
});
