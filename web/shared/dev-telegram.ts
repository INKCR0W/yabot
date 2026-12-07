// Dev-only stand-in for the Telegram client: draws the native header and MainButton so pages can be
// used in a normal browser. Query options: theme=dark, lang=en, start=<start_param>, tg=0 (plain browser).

type Listener = () => void;
type ButtonParams = { text?: string; is_active?: boolean };

const themes: Record<"light" | "dark", Record<string, string>> = {
  light: {
    bg_color: "#ffffff", secondary_bg_color: "#efeff4", text_color: "#000000", hint_color: "#8e8e93",
    link_color: "#2481cc", button_color: "#2481cc", button_text_color: "#ffffff", section_bg_color: "#ffffff",
    section_header_text_color: "#6d6d72", section_separator_color: "#c8c7cc", destructive_text_color: "#e53935",
    accent_text_color: "#2481cc", subtitle_text_color: "#8e8e93", header_bg_color: "#efeff4", bottom_bar_bg_color: "#efeff4",
  },
  dark: {
    bg_color: "#1c1c1d", secondary_bg_color: "#000000", text_color: "#ffffff", hint_color: "#98989e",
    link_color: "#3e88f7", button_color: "#3e88f7", button_text_color: "#ffffff", section_bg_color: "#2c2c2e",
    section_header_text_color: "#8d8e93", section_separator_color: "#3d3d3f", destructive_text_color: "#eb5545",
    accent_text_color: "#3e88f7", subtitle_text_color: "#98989e", header_bg_color: "#1c1c1d", bottom_bar_bg_color: "#1c1c1d",
  },
};

const headerHeightPx = 44;
const bottomBarHeightPx = 66;

function element<K extends keyof HTMLElementTagNameMap>(tag: K, style: Partial<CSSStyleDeclaration>) {
  const node = document.createElement(tag);
  Object.assign(node.style, style);
  return node;
}

function listeners() {
  const set = new Set<Listener>();
  return {
    add: (listener: Listener) => void set.add(listener),
    remove: (listener: Listener) => void set.delete(listener),
    fire: () => set.forEach(listener => listener()),
  };
}

export function installDevTelegram() {
  const query = new URLSearchParams(location.search);
  const realApp = window.Telegram?.WebApp;
  if (query.get("tg") === "0" || realApp?.initData) {
    return;
  }
  const scheme = query.get("theme") === "dark" ? "dark" : "light";
  const theme = themes[scheme];
  const root = document.documentElement.style;
  for (const [key, value] of Object.entries(theme)) {
    root.setProperty(`--tg-theme-${key.replaceAll("_", "-")}`, value);
  }
  root.setProperty("--tg-color-scheme", scheme);
  root.setProperty("--tg-content-safe-area-inset-top", `${headerHeightPx}px`);

  const header = element("div", {
    position: "fixed", top: "0", left: "0", right: "0", zIndex: "100", height: `${headerHeightPx}px`,
    display: "flex", alignItems: "center", justifyContent: "center", background: theme.header_bg_color,
    borderBottom: `0.5px solid ${theme.section_separator_color}`, color: theme.text_color,
    font: "600 15px system-ui, sans-serif",
  });
  const back = element("button", {
    position: "absolute", left: "8px", height: "36px", padding: "0 10px", border: "0", borderRadius: "10px",
    background: "none", color: theme.link_color, font: "inherit", fontWeight: "400", cursor: "pointer", display: "none",
  });
  back.textContent = "‹ 返回";
  const title = element("span", {});
  title.textContent = "YaBot (dev)";
  header.append(back, title);

  const bar = element("div", {
    position: "fixed", bottom: "0", left: "0", right: "0", zIndex: "100", height: `${bottomBarHeightPx}px`,
    padding: "8px 12px 12px", background: theme.bottom_bar_bg_color, display: "none",
  });
  const main = element("button", {
    width: "100%", maxWidth: "640px", height: "46px", margin: "0 auto", display: "block", border: "0",
    borderRadius: "10px", background: theme.button_color, color: theme.button_text_color,
    font: "600 15px system-ui, sans-serif", cursor: "pointer",
  });
  bar.append(main);
  document.body.append(header, bar);

  const backClicks = listeners();
  const mainClicks = listeners();
  const mainState = { text: "Continue", active: true, visible: false, progress: false };
  const renderMain = () => {
    main.textContent = mainState.progress ? "…" : mainState.text;
    main.disabled = !mainState.active || mainState.progress;
    main.style.opacity = main.disabled ? "0.6" : "1";
    bar.style.display = mainState.visible ? "block" : "none";
    root.setProperty("--tg-safe-area-inset-bottom", mainState.visible ? `${bottomBarHeightPx}px` : "0px");
  };
  back.addEventListener("click", backClicks.fire);
  main.addEventListener("click", () => {
    if (!main.disabled) {
      mainClicks.fire();
    }
  });

  const user = { id: 1, first_name: "Dev", language_code: query.get("lang") ?? navigator.language };
  const startParam = query.get("start") ?? undefined;
  const fake = {
    initData: new URLSearchParams({ user: JSON.stringify(user), auth_date: "0", hash: "dev" }).toString(),
    initDataUnsafe: { user, start_param: startParam },
    colorScheme: scheme,
    isVersionAtLeast: () => true,
    ready() {},
    expand() {},
    close() {
      document.body.textContent = "Closed (dev)";
    },
    onEvent() {},
    offEvent() {},
    MainButton: {
      setParams(params: ButtonParams) {
        mainState.text = params.text ?? mainState.text;
        mainState.active = params.is_active ?? mainState.active;
        renderMain();
      },
      show() {
        mainState.visible = true;
        renderMain();
      },
      hide() {
        mainState.visible = false;
        renderMain();
      },
      showProgress(leaveActive = false) {
        mainState.progress = true;
        mainState.active = leaveActive;
        renderMain();
      },
      hideProgress() {
        mainState.progress = false;
        mainState.active = true;
        renderMain();
      },
      onClick: mainClicks.add,
      offClick: mainClicks.remove,
    },
    BackButton: {
      show() {
        back.style.display = "block";
      },
      hide() {
        back.style.display = "none";
      },
      onClick: backClicks.add,
      offClick: backClicks.remove,
    },
    showPopup(params: { title?: string; message: string }, callback: (id: string) => void) {
      const prompt = params.title ? `${params.title}\n\n${params.message}` : params.message;
      callback(confirm(prompt) ? "confirm" : "cancel");
    },
    showConfirm(message: string, callback: (ok: boolean) => void) {
      callback(confirm(message));
    },
    enableClosingConfirmation() {},
    disableClosingConfirmation() {},
    setHeaderColor() {},
    setBackgroundColor() {},
    disableVerticalSwipes() {},
    openLink(url: string) {
      open(url, "_blank", "noopener,noreferrer");
    },
  };
  window.Telegram = { ...window.Telegram, WebApp: fake } as unknown as typeof window.Telegram;
}
