import type { BottomButtonParams, WebApp } from "telegram-web-app";

export type ConfirmationPopup = {
  title?: string;
  message: string;
  confirmText: string;
  cancelText: string;
};

function webApp(): WebApp | undefined {
  const app = globalThis.window?.Telegram?.WebApp;
  // The official script also creates a WebApp object in standalone browsers.
  return app?.initData ? app : undefined;
}

function supported(version: string): WebApp | undefined {
  const app = webApp();
  return app?.isVersionAtLeast?.(version) ? app : undefined;
}

export const tg = {
  ready() {
    webApp()?.ready();
  },
  expand() {
    webApp()?.expand();
  },
  close() {
    webApp()?.close();
  },
  initData() {
    return webApp()?.initData ?? "";
  },
  languageCode() {
    return webApp()?.initDataUnsafe.user?.language_code;
  },
  colorScheme() {
    return webApp()?.colorScheme ?? "light";
  },
  startParam() {
    return webApp()?.initDataUnsafe.start_param;
  },
  onThemeChanged(listener: () => void) {
    const app = webApp();
    app?.onEvent("themeChanged", listener);
    return () => {
      app?.offEvent("themeChanged", listener);
    };
  },
  mainButton: {
    set(params: Pick<BottomButtonParams, "text" | "is_active">) {
      webApp()?.MainButton.setParams(params);
    },
    show() {
      webApp()?.MainButton.show();
    },
    hide() {
      webApp()?.MainButton.hide();
    },
    showProgress(leaveActive = false) {
      webApp()?.MainButton.showProgress(leaveActive);
    },
    hideProgress() {
      webApp()?.MainButton.hideProgress();
    },
    onClick(listener: () => void) {
      const button = webApp()?.MainButton;
      button?.onClick(listener);
      return () => {
        button?.offClick(listener);
      };
    },
  },
  backButton: {
    show() {
      supported("6.1")?.BackButton.show();
    },
    hide() {
      supported("6.1")?.BackButton.hide();
    },
    onClick(listener: () => void) {
      const button = supported("6.1")?.BackButton;
      button?.onClick(listener);
      return () => {
        button?.offClick(listener);
      };
    },
  },
  async showPopup({ title, message, confirmText, cancelText }: ConfirmationPopup): Promise<boolean> {
    const app = supported("6.2");
    if (!app) {
      const prompt = title ? `${title}\n\n${message}` : message;
      return globalThis.window?.confirm(prompt) ?? false;
    }
    return new Promise((resolve) => {
      app.showPopup({
        title,
        message,
        buttons: [
          { id: "cancel", type: "default", text: cancelText },
          { id: "confirm", type: "default", text: confirmText },
        ],
      }, (id) => resolve(id === "confirm"));
    });
  },
  async showConfirm(message: string): Promise<boolean> {
    const app = supported("6.2");
    if (!app) {
      return globalThis.window?.confirm(message) ?? false;
    }
    return new Promise((resolve) => app.showConfirm(message, resolve));
  },
  enableClosingConfirmation() {
    supported("6.2")?.enableClosingConfirmation();
  },
  disableClosingConfirmation() {
    supported("6.2")?.disableClosingConfirmation();
  },
  setHeaderColor(color: string) {
    supported("6.1")?.setHeaderColor(color);
  },
  setBackgroundColor(color: string) {
    supported("6.1")?.setBackgroundColor(color);
  },
  disableVerticalSwipes() {
    supported("7.7")?.disableVerticalSwipes();
  },
  openLink(url: string) {
    const app = supported("6.1");
    if (app) {
      app.openLink(url);
    } else {
      globalThis.window?.open(url, "_blank", "noopener,noreferrer");
    }
  },
};
