import type { VNode } from "preact";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Banner, Cell, Section, Switch, TextArea, TextInput } from "../components";
import { useMainButton } from "../main-button";
import { resetStack, stack } from "../store";
import { settingsText } from "../text";
import { ClassifierPage } from "./classifier";

// Keeps signals between renders in hook order; effects run once, as on mount.
const hooks = vi.hoisted(() => ({ slots: [] as unknown[], next: 0 }));
vi.mock("preact/hooks", async original => ({
  ...await original<typeof import("preact/hooks")>(),
  useContext: () => stack.value[0]!.id,
  useId: () => "field",
  useMemo: (create: () => unknown) => hooks.slots[hooks.next++] ??= create(),
  useRef: (current: unknown) => hooks.slots[hooks.next++] ??= { current },
  useLayoutEffect: () => {},
  useEffect: (effect: () => unknown) => {
    const index = hooks.next++;
    if (!(index in hooks.slots)) {
      hooks.slots[index] = undefined;
      effect();
    }
  },
}));
vi.mock("@preact/signals", async original => {
  const signals = await original<typeof import("@preact/signals")>();
  return { ...signals, useSignal: (value: unknown) => hooks.slots[hooks.next++] ??= signals.signal(value) };
});
vi.mock("../main-button", () => ({ useMainButton: vi.fn() }));

type Props = Record<string, unknown>;

// Expands function components other than the shared ones, so nested sections are found too.
const shared = new Set<unknown>([Banner, Cell, Section, Switch, TextArea, TextInput]);
function findAll(node: unknown, type: unknown): Props[] {
  if (Array.isArray(node)) {
    return node.flatMap(child => findAll(child, type));
  }
  if (node === null || typeof node !== "object" || !("props" in node)) {
    return [];
  }
  const { type: own, props } = node as VNode<Props>;
  if (typeof own === "function" && !shared.has(own)) {
    return findAll((own as (props: Props) => unknown)(props), type);
  }
  return [...(own === type ? [props] : []), ...findAll(props.value, type), ...findAll(props.children, type)];
}

function render() {
  hooks.next = 0;
  return ClassifierPage();
}
const button = () => {
  render();
  return vi.mocked(useMainButton).mock.calls.at(-1)![0];
};
const values = () => Object.fromEntries(findAll(render(), Cell).map(({ title, value }) =>
  [title, typeof value === "object" ? (value as VNode<Props>).props.children : value]));

const working = { available: true, model: "abc", review: true };
const unsure = { ad: "unsure", ad_score: 0.412, part: "text", adult: false, adult_score: 0.02 };
const text = settingsText();

beforeEach(() => resetStack([{ kind: "classifier" }]));
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  hooks.slots = [];
});

it.each([
  ["working", working, { [text.classifierStatus]: text.classifierWorking, [text.classifierModel]: "abc", [text.aiReview]: text.configured }, text.classifierTest],
  ["without an AI service", { ...working, review: false }, { [text.classifierStatus]: text.classifierWorking, [text.classifierModel]: "abc", [text.aiReview]: text.notConfigured }, text.classifierTest],
  ["down", { ...working, available: false }, { [text.classifierStatus]: text.classifierDown }, text.retry],
])("shows a service that is %s", async (_name, status, cells, action) => {
  vi.stubGlobal("fetch", vi.fn(async () => Response.json(status)));
  await vi.waitFor(() => expect(values()).toMatchObject(cells));
  expect(button()?.text).toBe(action);
  expect(findAll(render(), TextArea)).toHaveLength(status.available ? 1 : 0);
});

it("tests a message and shows both judgments", async () => {
  const requests: unknown[] = [];
  let answer = Response.json({ check: { ...unsure, ad_score: 0.9962 }, review: { ...unsure, ad: "yes", ad_score: 1, part: "name", adult: true, adult_score: 0.8 }, review_failed: false, elapsed_ms: 1304 });
  vi.stubGlobal("fetch", vi.fn(async (path: string, init?: RequestInit) => {
    if (!path.endsWith("/test")) {
      return Response.json(working);
    }
    requests.push(JSON.parse(String(init!.body)));
    return answer;
  }));
  await vi.waitFor(() => expect(findAll(render(), TextArea)).toHaveLength(1));
  expect(button()!.disabled).toBe(true);

  (findAll(render(), TextArea)[0]!.onChange as (value: string) => void)("see my page");
  const [name, bio] = findAll(render(), TextInput);
  (name!.onChange as (value: string) => void)("Mika");
  (bio!.onChange as (value: string) => void)("jobs");
  expect(button()!.disabled).toBe(false);
  await button()!.onClick();
  expect(requests).toEqual([{ text: "see my page", name: "Mika", bio: "jobs", always_review: false }]);
  expect(values()).toMatchObject({
    [text.verdict]: text.verdicts.yes,
    [text.adPart]: "Name",
    [text.localModel]: `${text.leftToReview} · 0.99`,
    [text.afterReview]: `${text.verdicts.yes} · 1.00`,
    [text.adultContent]: `${text.yes} · 0.80`,
    [text.elapsed]: text.seconds("1.30"),
  });

  (findAll(render(), Switch)[0]!.onChange as (value: boolean) => void)(true);
  expect(values()).not.toHaveProperty(text.verdict);
  answer = Response.json({ check: unsure, review: null, review_failed: true, elapsed_ms: 20 });
  await button()!.onClick();
  expect(requests[1]).toMatchObject({ always_review: true });
  expect(values()).toMatchObject({ [text.verdict]: text.verdicts.unsure, [text.adPart]: "Message",
    [text.localModel]: `${text.leftToReview} · 0.41`, [text.afterReview]: text.reviewFailed });

  answer = Response.json({ check: { ...unsure, ad: "no" }, review: null, review_failed: false, elapsed_ms: 20 });
  await button()!.onClick();
  expect(values()).toMatchObject({ [text.verdict]: text.verdicts.no, [text.localModel]: `${text.verdicts.no} · 0.41`, [text.afterReview]: text.reviewUnused });
  expect(values()).not.toHaveProperty(text.adPart);
});

it("waits for an AI review that takes the longest allowed time", async () => {
  vi.stubGlobal("fetch", vi.fn((path: string, init?: RequestInit) => !path.endsWith("/test")
    ? Promise.resolve(Response.json(working))
    : new Promise((resolve, reject) => {
      init!.signal!.addEventListener("abort", () => reject(new Error("aborted")));
      setTimeout(() => resolve(Response.json({ check: unsure, review: null, review_failed: true, elapsed_ms: 35_000 })), 35_000);
    })));
  await vi.waitFor(() => expect(findAll(render(), TextArea)).toHaveLength(1));
  (findAll(render(), TextArea)[0]!.onChange as (value: string) => void)("hello");
  vi.useFakeTimers();
  const done = button()!.onClick();
  expect(button()!.progress).toBe(true);
  expect(findAll(render(), TextArea)[0]!.disabled).toBe(true);
  await vi.advanceTimersByTimeAsync(35_000);
  await done;
  expect(button()!.progress).toBe(false);
  expect(values()).toMatchObject({ [text.verdict]: text.verdicts.unsure, [text.afterReview]: text.reviewFailed });
});

it("closes the page to someone who is no longer a maintainer", async () => {
  vi.stubGlobal("fetch", vi.fn(async (path: string) => path.endsWith("/test")
    ? Response.json({ error: { code: "forbidden", message: "No access." } }, { status: 403 })
    : Response.json(working)));
  await vi.waitFor(() => expect(findAll(render(), TextArea)).toHaveLength(1));
  (findAll(render(), TextArea)[0]!.onChange as (value: string) => void)("hello");
  await button()!.onClick();
  expect(findAll(render(), TextArea)).toHaveLength(0);
});

it("does not call a missing AI service a failure", async () => {
  vi.stubGlobal("fetch", vi.fn(async (path: string) => Response.json(path.endsWith("/test")
    ? { check: unsure, review: null, review_failed: true, elapsed_ms: 20 }
    : { ...working, review: false })));
  await vi.waitFor(() => expect(findAll(render(), TextArea)).toHaveLength(1));
  (findAll(render(), TextArea)[0]!.onChange as (value: string) => void)("hello");
  await button()!.onClick();
  expect(values()).toMatchObject({ [text.localModel]: `${text.verdicts.unsure} · 0.41`, [text.afterReview]: text.notConfigured });
});

it("drops the last result and explains when the service gives none", async () => {
  let answer = () => Response.json({ check: unsure, review: null, review_failed: false, elapsed_ms: 20 });
  vi.stubGlobal("fetch", vi.fn(async (path: string) => path.endsWith("/test") ? answer() : Response.json(working)));
  await vi.waitFor(() => expect(findAll(render(), TextArea)).toHaveLength(1));
  (findAll(render(), TextArea)[0]!.onChange as (value: string) => void)("hello");
  await button()!.onClick();
  expect(values()).toHaveProperty(text.verdict);
  answer = () => Response.json({ error: { code: "busy", message: "The server is busy." } }, { status: 503 });
  await button()!.onClick();
  expect(values()).not.toHaveProperty(text.verdict);
  expect(findAll(render(), Banner)[0]!.message).toBe(text.classifierFailed);
});
