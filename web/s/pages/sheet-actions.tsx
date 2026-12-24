import { useSignal } from "@preact/signals";
import { useEffect, useRef, useState } from "preact/hooks";
import { tg } from "../../shared/tg";
import type { ConfirmationPopup } from "../../shared/tg";
import { errorKind } from "../errors";
import { call, chatPath, useNavigate } from "../store";
import { settingsText } from "../text";
import type { useDetail } from "./person-sheet";

// A ban declines a running verification in the background, which usually takes less than this.
const refreshDelayMs = 1000;

export type Notice = { message: string; isFailure: boolean };

type Request<T, R> = {
  popup?: ConfirmationPopup;
  method: "POST" | "DELETE";
  path: string;
  // What to say about the answer, and what it changed in the details, if anything.
  done: (answer: R) => { notice: Notice; change?: Partial<T> };
};

// Runs the changes of a sheet one at a time. onChanged is called once the sheet is closed, if there was a change.
export function useSheetActions<T>(chatID: number, { setDetail, refresh, abort }: ReturnType<typeof useDetail<T>>, onChanged: () => void) {
  const text = settingsText();
  const [notice, setNotice] = useState<Notice>();
  const navigate = useNavigate();
  const acting = useSignal(false);
  const changed = useRef(false);
  const closed = useRef(false);
  const refreshTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);

  useEffect(() => () => {
    clearTimeout(refreshTimer.current);
    closed.current = true;
    if (changed.current) {
      onChanged();
    }
  }, []);

  async function act<R>({ popup, method, path, done }: Request<T, R>) {
    if (acting.value) {
      return;
    }
    acting.value = true;
    try {
      if (popup && !(await tg.showPopup(popup)) || closed.current) {
        return;
      }
      setNotice(undefined);
      // A refresh still running would bring back the state before this change.
      clearTimeout(refreshTimer.current);
      abort();
      const result = await call<R>(method, chatPath(chatID, path));
      const answer = result.ok ? done(result.data) : undefined;
      const change = answer?.change;
      if (closed.current) {
        if (change) {
          onChanged();
        }
        return;
      }
      if (!result.ok) {
        if (errorKind(result) === "forbidden") {
          navigate({ type: "claim", chatID });
        } else {
          setNotice({ message: result.code === "limit_reached" ? text.blacklistFull : result.message, isFailure: true });
        }
        return;
      }
      setNotice(answer?.notice);
      if (change) {
        changed.current = true;
        setDetail(previous => previous.status === "ready" ? { status: "ready", data: { ...previous.data, ...change } } : previous);
        refreshTimer.current = setTimeout(refresh, refreshDelayMs);
      }
    } finally {
      acting.value = false;
    }
  }

  return { act, isActing: acting.value, notice };
}

type SheetActionsProps = {
  actions: readonly { label: string; danger?: boolean; onClick: () => void }[];
  disabled: boolean;
  notice: Notice | undefined;
  // Shown while there is no notice.
  hint?: string;
};

export function SheetActions({ actions, disabled, notice, hint }: SheetActionsProps) {
  if (actions.length === 0 && !notice) {
    return null;
  }
  return (
    <div class="person-section">
      {actions.length > 0 && (
        <div class="settings-section-card">
          {actions.map(({ label, danger, onClick }) => (
            <button type="button" class="person-action" data-tone={danger ? "danger" : "link"} disabled={disabled} onClick={onClick}>
              {label}
            </button>
          ))}
        </div>
      )}
      {notice
        ? (
          <p class="settings-section-footer" data-tone={notice.isFailure ? "danger" : undefined} role={notice.isFailure ? "alert" : "status"}>
            {notice.message}
          </p>
        )
        : hint && <p class="settings-section-footer">{hint}</p>}
    </div>
  );
}
