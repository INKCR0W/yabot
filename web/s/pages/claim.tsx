import { useSignal } from "@preact/signals";
import { useEffect } from "preact/hooks";
import { Banner, FullPage } from "../components";
import { LockIcon } from "../icons";
import { forgetChat } from "../last-seen";
import { useMainButton } from "../main-button";
import { call, chatPath, useNavigate } from "../store";
import { settingsText } from "../text";

export function ClaimPage({ chatID }: { chatID: number }) {
  const text = settingsText();
  const navigate = useNavigate();
  const claiming = useSignal(false);
  const error = useSignal("");
  useEffect(() => forgetChat(chatID), [chatID]);

  async function claim() {
    if (claiming.value) {
      return;
    }
    claiming.value = true;
    error.value = "";
    const result = await call("POST", chatPath(chatID, "/claim"), {});
    claiming.value = false;
    if (result.ok) {
      navigate({ type: "replace", page: { kind: "chat", chatID } });
    } else {
      error.value = result.message;
    }
  }

  useMainButton({ text: text.claimButton, onClick: claim, progress: claiming.value });

  return (
    <>
      {error.value && <Banner message={error.value} />}
      <FullPage icon={<LockIcon />} title={text.claimTitle} message={text.claimHint} />
    </>
  );
}
