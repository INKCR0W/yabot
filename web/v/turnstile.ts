import type { WidgetEvent } from "./app";
import type { Site } from "./machine";

type Options = {
  sitekey: string;
  action: string;
  cData: string;
  theme: "light" | "dark";
  language: string;
  size: "flexible";
  retry: "never";
  "refresh-expired": "auto";
  callback(token: string): void;
  "error-callback"(code: string): boolean;
  "before-interactive-callback"(): void;
  "unsupported-callback"(): void;
};

export type Turnstile = {
  render(container: HTMLElement, options: Options): string | undefined;
  reset(id: string): void;
};

declare global {
  interface Window {
    turnstile?: Turnstile;
  }
}

const scriptURL = "https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit";

let loading: Promise<Turnstile> | undefined;

// Loading the script from the module, not from the HTML, so its load error can always be observed.
export function loadTurnstile(): Promise<Turnstile> {
  loading ??= new Promise((resolve, reject) => {
    const script = document.createElement("script");
    script.src = scriptURL;
    script.async = true;
    script.onload = () => (window.turnstile ? resolve(window.turnstile) : reject(new Error("turnstile missing")));
    script.onerror = () => reject(new Error("turnstile load failed"));
    document.head.append(script);
  });
  return loading;
}

type WidgetOptions = {
  box: HTMLElement;
  language: "zh" | "en";
  theme: () => "light" | "dark";
  load?: () => Promise<Turnstile>;
};

export function createWidget({ box, language, theme, load = loadTurnstile }: WidgetOptions) {
  let api: Turnstile | undefined;
  let id: string | undefined;
  // Renders requested while the script loads collapse into the latest one.
  let pending: { site: Site; onEvent: (event: WidgetEvent) => void } | undefined;

  function draw(turnstile: Turnstile, site: Site, onEvent: (event: WidgetEvent) => void) {
    // The widget counts as loaded only once Turnstile calls back; an id alone does not mean the iframe loaded.
    let isLoaded = false;
    const loaded = () => {
      if (!isLoaded) {
        isLoaded = true;
        onEvent({ type: "widget-ready" });
      }
    };
    try {
      id = turnstile.render(box, {
        sitekey: site.site_key,
        action: site.action,
        cData: site.cdata,
        theme: theme(),
        language: language === "zh" ? "zh-cn" : "en",
        size: "flexible",
        // Failures are counted by the page, so Turnstile must not retry on its own.
        retry: "never",
        "refresh-expired": "auto",
        callback: (token) => {
          loaded();
          onEvent({ type: "token", token });
        },
        "error-callback": (code) => {
          loaded();
          onEvent({ type: "widget-error", code: String(code) });
          return true;
        },
        "before-interactive-callback": loaded,
        "unsupported-callback": () => {
          loaded();
          onEvent({ type: "widget-fail", code: "unsupported" });
        },
      });
    } catch {
      onEvent({ type: "widget-fail", code: "load_error" });
    }
  }

  return {
    render(site: Site, onEvent: (event: WidgetEvent) => void) {
      if (api) {
        draw(api, site, onEvent);
        return;
      }
      const isWaiting = pending !== undefined;
      pending = { site, onEvent };
      if (isWaiting) {
        return;
      }
      load().then((turnstile) => {
        api = turnstile;
        const next = pending;
        pending = undefined;
        if (next) {
          draw(turnstile, next.site, next.onEvent);
        }
      }, () => {
        const next = pending;
        pending = undefined;
        next?.onEvent({ type: "widget-fail", code: "load_error" });
      });
    },
    reset() {
      if (api && id !== undefined) {
        api.reset(id);
      }
    },
    drop() {
      pending = undefined;
    },
  };
}
