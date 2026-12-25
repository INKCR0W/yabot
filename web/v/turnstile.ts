import type { WidgetEvent } from "./app";
import type { Site } from "./machine";

type Options = {
  sitekey: string;
  action: string;
  cData: string;
  theme: "light" | "dark";
  language: string;
  size: "normal";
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

// Every call is a fresh attempt with a new script element; only a successful load is kept, as window.turnstile.
export function loadTurnstile(): Promise<Turnstile> {
  if (window.turnstile) {
    return Promise.resolve(window.turnstile);
  }
  return new Promise((resolve, reject) => {
    const script = document.createElement("script");
    const fail = () => {
      script.remove();
      reject(new Error("turnstile load failed"));
    };
    script.src = scriptURL;
    script.async = true;
    script.onload = () => (window.turnstile ? resolve(window.turnstile) : fail());
    script.onerror = fail;
    document.head.append(script);
  });
}

type WidgetOptions = {
  box: HTMLElement;
  language: () => "zh" | "en";
  theme: () => "light" | "dark";
  load?: () => Promise<Turnstile>;
};

export function createWidget({ box, language, theme, load = loadTurnstile }: WidgetOptions) {
  let api: Turnstile | undefined;
  let id: string | undefined;
  let pending: Promise<Turnstile> | undefined;
  let isReady = false;
  // What should be on screen; cleared once the page is done with the widget, which stops loads, renders and resets.
  let target: { site: Site; onEvent: (event: WidgetEvent) => void } | undefined;

  function draw(turnstile: Turnstile, site: Site, onEvent: (event: WidgetEvent) => void) {
    // Only a token or an interactive challenge proves the widget loaded; errors just use up the failure budget.
    isReady = false;
    const loaded = () => {
      if (!isReady) {
        isReady = true;
        onEvent({ type: "widget-ready" });
      }
    };
    try {
      id = turnstile.render(box, {
        sitekey: site.site_key,
        action: site.action,
        cData: site.cdata,
        theme: theme(),
        language: language() === "zh" ? "zh-cn" : "en",
        size: "normal",
        // Failures are counted by the page, so Turnstile must not retry on its own.
        retry: "never",
        "refresh-expired": "auto",
        callback: (token) => {
          loaded();
          onEvent({ type: "token", token });
        },
        "error-callback": (code) => {
          onEvent({ type: "widget-failed", code: String(code), phase: "challenge" });
          return true;
        },
        "before-interactive-callback": loaded,
        "unsupported-callback": () => {
          onEvent({ type: "widget-failed", code: "unsupported", phase: "load" });
        },
      });
    } catch {
      onEvent({ type: "widget-failed", code: "load_error", phase: "load" });
    }
  }

  // Loads the script if it never loaded, then draws the widget. Callers only get here while nothing is drawn.
  function show() {
    if (!target || pending) {
      return;
    }
    if (api) {
      draw(api, target.site, target.onEvent);
      return;
    }
    fetchScript();
  }

  function fetchScript() {
    const current = load();
    pending = current;
    current.then((turnstile) => {
      if (pending !== current) {
        return;
      }
      pending = undefined;
      api = turnstile;
      show();
    }, () => {
      if (pending !== current) {
        return;
      }
      pending = undefined;
      target?.onEvent({ type: "script-failed" });
    });
  }

  // A new script element would join a request that still hangs, so that one has to go first. Before render the page's
  // own files may still be loading, and stop() would cancel them too.
  function cancelLoad() {
    if (target && pending) {
      window.stop();
      pending = undefined;
    }
  }

  return {
    // Starts the download before the site is known. If it fails before render, render simply loads again.
    preload: fetchScript,
    render(site: Site, onEvent: (event: WidgetEvent) => void) {
      target = { site, onEvent };
      show();
    },
    retry() {
      if (target && api && id !== undefined) {
        api.reset(id);
        return;
      }
      cancelLoad();
      show();
    },
    reset() {
      if (target && api && id !== undefined) {
        isReady = false;
        api.reset(id);
      }
    },
    isScriptLoaded: () => api !== undefined,
    drop() {
      cancelLoad();
      target = undefined;
    },
  };
}
