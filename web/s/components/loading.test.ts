import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { MoreCell } from "./loading";

// Runs effects at once and gives refs an element, as after a mount.
vi.mock("preact/hooks", async original => ({
  ...await original<typeof import("preact/hooks")>(),
  useEffect: (effect: () => void) => effect(),
  useRef: () => ({ current: {} }),
}));

let margin: string | undefined;
let near: ((entries: { isIntersecting: boolean }[]) => void) | undefined;
const disconnect = vi.fn();

beforeEach(() => {
  near = undefined;
  disconnect.mockReset();
  vi.stubGlobal("IntersectionObserver", class {
    constructor(callback: typeof near, options?: IntersectionObserverInit) {
      near = callback;
      margin = options?.rootMargin;
    }
    observe() {}
    disconnect = disconnect;
  });
});
afterEach(() => {
  vi.unstubAllGlobals();
});

it("loads the next page once when its row comes near the view", () => {
  const onClick = vi.fn();
  MoreCell({ loading: false, failed: false, auto: true, onClick });
  expect(margin).toBe("1600px 0px");
  near!([{ isIntersecting: false }]);
  expect(onClick).not.toHaveBeenCalled();
  near!([{ isIntersecting: true }]);
  expect(onClick).toHaveBeenCalledOnce();
  expect(disconnect).toHaveBeenCalledOnce();
});

it.each([
  ["it is not asked to", { loading: false, failed: false }],
  ["a page is loading", { loading: true, failed: false, auto: true }],
  ["the last load failed", { loading: false, failed: true, auto: true }],
  ["the list is refreshing", { loading: false, failed: false, disabled: true, auto: true }],
])("waits for a tap when %s", (_name, props) => {
  MoreCell({ ...props, onClick: () => {} });
  expect(near).toBeUndefined();
});
