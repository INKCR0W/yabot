import type { VNode } from "preact";
import { afterEach, expect, it, vi } from "vitest";
import { useMainButton } from "../main-button";
import { resetStack, stack } from "../store";
import { Banner, Switch } from "../components";
import { AlertsPage } from "./maintainer";

// Keep the signals of both components across renders and run mount effects once.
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
  return {
    ...signals,
    useSignal: (value: unknown) => hooks.slots[hooks.next++] ??= signals.signal(value),
    useComputed: (compute: () => unknown) => hooks.slots[hooks.next++] ??= signals.computed(compute),
  };
});
vi.mock("../main-button", () => ({ useMainButton: vi.fn() }));

function find<P>(node: unknown, type: (props: P) => unknown): P | undefined {
  if (Array.isArray(node)) {
    return node.map(child => find(child, type)).find(Boolean);
  }
  if (node === null || typeof node !== "object" || !("props" in node)) {
    return undefined;
  }
  const { type: own, props } = node as VNode<Record<string, unknown>>;
  return own === type ? props as P : find(props.value, type) ?? find(props.children, type);
}

function page() {
  hooks.next = 0;
  const { type, props } = AlertsPage() as VNode;
  const view = props && "data" in props ? (type as (props: unknown) => unknown)(props) : undefined;
  return { switch: find(view, Switch), banner: find(view, Banner)?.message, button: vi.mocked(useMainButton).mock.calls.at(-1)?.[0] };
}

afterEach(() => {
  vi.unstubAllGlobals();
});

it("saves the alert settings against the loaded version and shows a conflict", async () => {
  vi.stubGlobal("navigator", { language: "en" });
  resetStack([{ kind: "alerts" }]);
  const replies = [
    Response.json({ etag: '"true:0"', maintainers: true, status_channel: null }),
    Response.json({ etag: '"false:0"', maintainers: false, status_channel: null }),
    Response.json({ error: { code: "conflict", message: "Changed" } }, { status: 409 }),
  ];
  const fetch = vi.fn<typeof globalThis.fetch>(async () => replies.shift()!);
  vi.stubGlobal("fetch", fetch);
  page();
  await vi.waitFor(() => expect(page().switch).toBeDefined());

  const save = async (checked: boolean) => {
    page().switch!.onChange(checked);
    await page().button!.onClick();
    return new Headers(fetch.mock.calls.at(-1)![1]!.headers).get("If-Match");
  };
  expect(await save(false)).toBe('"true:0"');
  expect(page().banner).toBeUndefined();
  expect(await save(true)).toBe('"false:0"');
  expect(page().banner).toBe("Changed");
  expect(page().switch!.checked).toBe(true);
});
