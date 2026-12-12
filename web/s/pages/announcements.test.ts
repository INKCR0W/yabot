import type { VNode } from "preact";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { tg } from "../../shared/tg";
import { Banner, TextArea } from "../components";
import { useMainButton } from "../main-button";
import { resetStack, stack } from "../store";
import { AnnouncementsPage } from "./announcements";
import { MaintainerDenied } from "./common";

// Keep the page's signals across renders and run its mount effect once.
const hooks = vi.hoisted(() => ({ slots: [] as unknown[], next: 0 }));
vi.mock("preact/hooks", async original => ({
  ...await original<typeof import("preact/hooks")>(),
  useContext: () => stack.value[0]!.id,
  useId: () => "field",
  useRef: (current: unknown) => hooks.slots[hooks.next++] ??= { current },
  useEffect: (effect: () => unknown) => hooks.slots[hooks.next++] ??= effect(),
}));
vi.mock("@preact/signals", async original => {
  const signals = await original<typeof import("@preact/signals")>();
  return { ...signals, useSignal: (value: unknown) => hooks.slots[hooks.next++] ??= signals.signal(value) };
});
vi.mock("../main-button", () => ({ useMainButton: vi.fn() }));

function find<P>(node: unknown, type: ((props: P) => unknown) | string): P | undefined {
  if (Array.isArray(node)) {
    for (const child of node) {
      const found = find(child, type);
      if (found) {
        return found;
      }
    }
  } else if (node && typeof node === "object" && "type" in node) {
    const vnode = node as VNode<P>;
    if (typeof type === "string" && typeof vnode.type === "function") {
      return find((vnode.type as (props: P) => unknown)(vnode.props), type);
    }
    return vnode.type === type ? vnode.props : find(vnode.props.children, type);
  }
}

function page() {
  hooks.next = 0;
  const view = AnnouncementsPage();
  return {
    button: vi.mocked(useMainButton).mock.calls.at(-1)![0],
    draft: find(view, TextArea),
    banner: find(view, Banner)?.message,
    progress: find(view, "progress"),
    denied: find(view, MaintainerDenied)?.message,
  };
}

const running = { running: true, sent: 1, total: 2, failed: 0 };
const finished = { ...running, running: false, sent: 2 };
const json = (data: unknown, status = 200) => new Response(JSON.stringify(data), { status });
const failure = (status: number) => json({ error: { code: "error", message: "Server message" } }, status);
const fetch = vi.fn<typeof globalThis.fetch>();
const methods = () => fetch.mock.calls.map(([, init]) => init?.method);

beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal("window", globalThis);
  vi.stubGlobal("navigator", { language: "en" });
  vi.stubGlobal("fetch", fetch);
  vi.spyOn(tg, "showPopup").mockResolvedValue(true);
  resetStack([{ kind: "announcements" }]);
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  vi.resetAllMocks();
  hooks.slots = [];
});

function pendingResponse() {
  let respond!: (response: Response) => void;
  fetch.mockReturnValueOnce(new Promise<Response>(resolve => { respond = resolve; }));
  return respond;
}

async function prepareDraft(previous: typeof finished | null = null) {
  fetch.mockResolvedValueOnce(json(previous));
  page();
  await vi.advanceTimersByTimeAsync(0);
  page().draft!.onChange("News");
  const button = page().button!;
  expect(button.disabled).toBe(false);
  return button;
}

async function sendDraft(status: number, ...progress: Response[]) {
  const button = await prepareDraft();
  if (status === 0) {
    fetch.mockRejectedValueOnce(new TypeError("Offline"));
  } else {
    fetch.mockResolvedValueOnce(failure(status));
  }
  for (const response of progress) {
    fetch.mockResolvedValueOnce(response);
  }
  await button.onClick();
  await vi.advanceTimersByTimeAsync(0);
}

it("hides stale progress and blocks resending until the first progress request completes", async () => {
  const button = await prepareDraft(finished);
  expect(page().progress).toMatchObject({ value: 2, max: 2 });
  fetch.mockResolvedValueOnce(failure(503));
  const respond = pendingResponse();
  await button.onClick();
  expect(methods()).toEqual(["GET", "POST", "GET"]);
  const waiting = page();
  expect(waiting.button!.disabled).toBe(true);
  await waiting.button!.onClick();
  expect(tg.showPopup).toHaveBeenCalledOnce();
  expect(methods()).toEqual(["GET", "POST", "GET"]);
  expect(waiting.progress).toBeUndefined();

  respond(json({ ...finished, sent: 5, total: 5 }));
  await vi.advanceTimersByTimeAsync(0);
  expect(page()).toMatchObject({ progress: { value: 5, max: 5 }, button: { disabled: false } });
});

it("does not fetch progress when a pending POST fails after leaving", async () => {
  const button = await prepareDraft();
  const respond = pendingResponse();
  const sending = button.onClick();
  await vi.advanceTimersByTimeAsync(0);
  expect(methods()).toEqual(["GET", "POST"]);
  resetStack([{ kind: "home" }]);
  respond(failure(503));
  await sending;
  expect(methods()).toEqual(["GET", "POST"]);
});

it("does not poll again after leaving during the polling delay", async () => {
  await sendDraft(503, failure(502));
  expect(methods()).toEqual(["GET", "POST", "GET"]);
  resetStack([{ kind: "home" }]);
  await vi.advanceTimersByTimeAsync(3000);
  expect(methods()).toEqual(["GET", "POST", "GET"]);
});

it.each([
  { status: 0, lang: "zh", warning: "没收到发送结果。请先看进度，确认没有发出再重发。" },
  { status: 503, lang: "en", warning: "Couldn't confirm whether it was sent. Check the progress before sending again." },
])("checks progress before allowing a resend after POST status $status", async ({ status, lang, warning }) => {
  vi.stubGlobal("navigator", { language: lang });
  await sendDraft(status, failure(502), json(running), json(finished));
  expect(methods()).toEqual(["GET", "POST", "GET"]);
  expect(page()).toMatchObject({ banner: warning, draft: { value: "News" }, button: { disabled: true } });
  await page().button!.onClick();
  expect(tg.showPopup).toHaveBeenCalledOnce();

  await vi.advanceTimersByTimeAsync(3000);
  expect(page()).toMatchObject({ banner: warning, button: { disabled: true } });
  await vi.advanceTimersByTimeAsync(3000);
  expect(methods()).toEqual(["GET", "POST", "GET", "GET", "GET"]);
  expect(page()).toMatchObject({ banner: warning, draft: { value: "News" }, button: { disabled: false } });
  page().draft!.onChange("Updated news");
  expect(page().banner).toBeUndefined();
});

it("keeps the warning after empty progress until another send is confirmed", async () => {
  await sendDraft(500, json(null));
  expect(page().banner).toBe("Couldn't confirm whether it was sent. Check the progress before sending again.");
  expect(page().button!.disabled).toBe(false);
  vi.mocked(tg.showPopup).mockResolvedValueOnce(false);
  await page().button!.onClick();
  expect(page().banner).toBeDefined();
  fetch.mockResolvedValueOnce(json({ ok: true }, 202)).mockResolvedValueOnce(json(finished));
  await page().button!.onClick();
  expect(page().banner).toBeUndefined();
  expect(page().draft!.value).toBe("");
  expect(methods()).toEqual(["GET", "POST", "GET", "POST", "GET"]);
});

it.each([400, 429])("keeps the server message without polling after POST status %i", async status => {
  await sendDraft(status);
  expect(page()).toMatchObject({ banner: "Server message", draft: { value: "News" }, button: { disabled: false } });
  expect(methods()).toEqual(["GET", "POST"]);
});

it("shows access denied after a forbidden POST", async () => {
  await sendDraft(403);
  expect(page()).toMatchObject({ denied: "Server message", button: undefined });
  expect(methods()).toEqual(["GET", "POST"]);
});

it("shows a conflict only while the other announcement is running", async () => {
  await sendDraft(409, json(running), json(finished));
  expect(page()).toMatchObject({ draft: { error: "Server message", value: "News" }, button: { disabled: true } });
  await vi.advanceTimersByTimeAsync(3000);
  expect(page()).toMatchObject({ draft: { error: "", value: "News" }, button: { disabled: false } });
});
