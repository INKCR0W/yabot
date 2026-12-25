import { language, syncDocumentLanguage } from "../shared/lang";
import { tg } from "../shared/tg";
import { copies, type Copy } from "./copy";
import { mainAction, type State } from "./machine";

type Actions = { close(): void; retry(): void };

function element(tag: string, className = "", text = ""): HTMLElement {
  const node = document.createElement(tag);
  node.className = className;
  node.textContent = text;
  return node;
}

export function formatRemaining(state: State): string {
  const deadlineMs = state.session?.deadlineMs ?? state.nowMs;
  const seconds = Math.max(0, Math.ceil((deadlineMs - state.nowMs) / 1000));
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, "0")}`;
}

// Stroked paths on a 24x24 grid, so every icon is centered with the same line weight.
const icons = {
  check: "M6 12.5l4 4 8-9",
  cross: "M7 7l10 10M17 7 7 17",
  clock: "M20 12a8 8 0 1 1-16 0 8 8 0 1 1 16 0M12 8v4.5l3 2",
  hourglass: "M7 4h10M7 20h10M8 4c0 4 4 5 4 8s-4 4-4 8M16 4c0 4-4 5-4 8s4 4 4 8",
  alert: "M12 6.5v7M12 17.5v.01",
  reload: "M18 12a6 6 0 1 1-1.8-4.3M17 4v4h-4",
};

type Icon = keyof typeof icons;

function icon(name: Icon, tone: "ok" | "bad" | "mute"): HTMLElement {
  const svgNS = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(svgNS, "svg");
  const path = document.createElementNS(svgNS, "path");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("aria-hidden", "true");
  path.setAttribute("d", icons[name]);
  svg.append(path);
  const circle = element("div", `icon ${tone}`);
  circle.append(svg);
  return circle;
}

function page(name: Icon, tone: "ok" | "bad" | "mute", title: string, hint: string): HTMLElement[] {
  return [icon(name, tone), element("h1", "big", title), element("div", "hint", hint)];
}

const resultIcons = {
  approved: ["check", "ok"],
  declined: ["cross", "bad"],
  queued: ["hourglass", "mute"],
  expired: ["clock", "mute"],
  error: ["alert", "mute"],
} as const;

function challenge(state: State, copy: Copy): HTMLElement[] {
  const session = state.session!;
  const title = element("h1", "big title", copy.join(session.title));
  if (state.isSlow) {
    return [title, element("div", "hint", copy.slowHint)];
  }
  const isRetry = session.attempt > 1;
  return [title, element("div", isRetry ? "hint danger" : "hint", isRetry ? copy.retryHint : copy.hint)];
}

function status(state: State, copy: Copy): (string | HTMLElement)[] {
  const session = state.session!;
  return [
    session.attempt > 1 ? copy.attempt(session.attempt, session.maxAttempts) : "",
    copy.remaining,
    element("span", "timer", formatRemaining(state)),
  ];
}

function body(state: State, copy: Copy): HTMLElement[] {
  switch (state.screen) {
    case "loading":
      return [
        element("span", "visually-hidden", copy.loading),
        element("div", "skel wide"),
        element("div", "skel"),
        element("div", "skel short"),
      ];
    case "challenge":
      return challenge(state, copy);
    case "checking":
      return [
        element("h1", "big title", copy.join(state.session?.title ?? "")),
        element("div", "hint", copy.checking),
        element("span", "spin"),
      ];
    case "passed":
      return page("check", "ok", ...copy.passed);
    case "deciding":
      return page("hourglass", "mute", ...copy.deciding);
    case "result": {
      const result = state.result ?? "error";
      if (state.isClientFail && (result === "declined" || result === "queued")) {
        return page("alert", "mute", copy.clientFail, copy.clientFailResults[result]);
      }
      const [name, tone] = resultIcons[result];
      return page(name, tone, ...resultText(state, copy));
    }
    case "error": {
      const error = state.error!;
      return page("alert", "mute", error.status === 404 ? copy.endedTitle : copy.errorTitle, error.message);
    }
    case "reopen":
      return page("reload", "mute", ...copy.reopen);
  }
}

export function resultText(state: State, copy: Copy): [string, string] {
  const result = state.result ?? "error";
  const [title, text] = copy.results[result];
  return [title, result === "declined" && state.isAdProfile ? copy.adProfile : text];
}

export function createView(root: HTMLElement, actions: Actions) {
  const content = element("div", "center");
  content.setAttribute("aria-live", "polite");
  // The countdown sits outside the live region so it is not announced every second.
  const countdown = element("div", "hint countdown");
  const widgetBox = element("div");
  const placeholder = element("div", "skel-box");
  const tray = element("div", "tray");
  const footnote = element("div", "footnote");
  const card = element("div", "card");
  tray.append(placeholder, widgetBox);
  card.append(content, countdown, tray, footnote);
  root.append(card);

  let current: State | undefined;
  tg.mainButton.onClick(() => {
    const action = current && mainAction(current);
    if (action === "retry") {
      actions.retry();
    } else if (action === "close") {
      actions.close();
    }
  });

  let shownKey = "";

  function show(state: State) {
    current = state;
    const action = mainAction(state);
    const { session } = state;
    const lang = language();
    const key = JSON.stringify([lang, state.screen, session?.title, session?.attempt, state.result, state.isClientFail, state.isAdProfile, state.error, action]);
    if (key === shownKey) {
      // Only the countdown changes between renders of the same page; rebuilding would replay its animations.
      const timer = countdown.querySelector(".timer");
      if (timer) {
        timer.textContent = formatRemaining(state);
      }
      return;
    }
    shownKey = key;

    const copy = copies[lang];
    syncDocumentLanguage();
    footnote.textContent = copy.footnote;

    const nodes = body(state, copy);
    if (state.screen === "error" && action === "retry") {
      const close = element("button", "link", copy.close);
      close.addEventListener("click", actions.close);
      nodes.push(close);
    }
    content.replaceChildren(...nodes);
    content.dataset.screen = state.screen;
    const isChallenge = state.screen === "challenge";
    countdown.replaceChildren(...(isChallenge ? status(state, copy) : []));
    countdown.hidden = !isChallenge;
    // Hide rather than detach: moving the Turnstile iframe in the DOM reloads it.
    tray.hidden = !(isChallenge || state.screen === "loading");
    footnote.hidden = !isChallenge;
    placeholder.hidden = isChallenge;
    widgetBox.hidden = !isChallenge;

    if (action) {
      tg.mainButton.set({ text: action === "retry" ? copy.retry : copy.close, is_active: true });
      tg.mainButton.show();
    } else {
      tg.mainButton.hide();
    }
  }

  return { widgetBox, show };
}
