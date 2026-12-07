import { useEffect, useRef } from "preact/hooks";
import { tg } from "../shared/tg";

type MainButton = { text: string; onClick: () => void; progress?: boolean; disabled?: boolean };

// Shows the Telegram MainButton while the calling page is mounted and a button is given.
export function useMainButton(button: MainButton | undefined) {
  const text = button?.text;
  const progress = Boolean(button?.progress);
  const disabled = Boolean(button?.disabled);
  const handler = useRef(button?.onClick);
  handler.current = button?.onClick;

  useEffect(() => {
    if (text === undefined) {
      return;
    }
    tg.mainButton.set({ text, is_active: !disabled });
    if (progress) {
      tg.mainButton.showProgress();
      return () => tg.mainButton.hideProgress();
    }
  }, [text, progress, disabled]);

  useEffect(() => {
    if (text === undefined) {
      return;
    }
    tg.mainButton.show();
    const off = tg.mainButton.onClick(() => handler.current?.());
    return () => {
      off();
      tg.mainButton.hide();
    };
  }, [text]);
}
