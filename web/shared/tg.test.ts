import { afterEach, expect, it, vi } from "vitest";
import { tg } from "./tg";

afterEach(() => vi.unstubAllGlobals());

function fakeDocument(visibilityState: string) {
  const target = new EventTarget();
  return Object.assign(target, { visibilityState });
}

function stubWebApp(version: string) {
  const handlers = new Map<string, () => void>();
  const app = {
    initData: "user=1",
    isVersionAtLeast: (wanted: string) => Number(version) >= Number(wanted),
    onEvent: vi.fn((event: string, handler: () => void) => handlers.set(event, handler)),
    offEvent: vi.fn((event: string) => handlers.delete(event)),
  };
  vi.stubGlobal("window", { Telegram: { WebApp: app } });
  return { app, handlers };
}

it("listens to the activated event when the client has it, and not to visibility", () => {
  const { app, handlers } = stubWebApp("8.0");
  const doc = fakeDocument("visible");
  vi.stubGlobal("document", doc);
  const listener = vi.fn();

  const stop = tg.onActivated(listener);
  handlers.get("activated")!();
  doc.dispatchEvent(new Event("visibilitychange"));
  expect(listener).toHaveBeenCalledTimes(1);

  stop();
  expect(app.offEvent).toHaveBeenCalledWith("activated", listener);
  expect(handlers.has("activated")).toBe(false);
});

it("falls back to the page becoming visible on older clients", () => {
  stubWebApp("7.0");
  const doc = fakeDocument("hidden");
  vi.stubGlobal("document", doc);
  const listener = vi.fn();

  const stop = tg.onActivated(listener);
  doc.dispatchEvent(new Event("visibilitychange"));
  expect(listener).not.toHaveBeenCalled();
  doc.visibilityState = "visible";
  doc.dispatchEvent(new Event("visibilitychange"));
  expect(listener).toHaveBeenCalledTimes(1);

  stop();
  doc.dispatchEvent(new Event("visibilitychange"));
  expect(listener).toHaveBeenCalledTimes(1);
});
