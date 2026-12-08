import { useComputed, useSignal } from "@preact/signals";
import type { FieldError } from "../../shared/api";
import { Banner } from "../components";
import { errorKind } from "../errors";
import { forgetChat } from "../last-seen";
import { useMainButton } from "../main-button";
import { initialForm, saveRequest } from "../patch";
import type { SaveResponse } from "../patch";
import { SpecForm } from "../schema/renderer";
import type { RenderedSpec } from "../schema/types";
import { call, chatPath, saving, useNavigate, useUnsavedChanges } from "../store";
import { settingsText } from "../text";
import { PageTitle } from "./common";

export function FeaturePage({ chatID, spec }: { chatID: number; spec: RenderedSpec }) {
  const text = settingsText();
  const navigate = useNavigate();
  const form = useSignal(initialForm(spec));
  const errors = useSignal<Record<string, FieldError>>({});
  const banner = useSignal("");

  const changed = useComputed(() => saveRequest(form.value) !== undefined);
  useUnsavedChanges(changed);

  async function save() {
    const request = saveRequest(form.value);
    if (saving.value || !request) {
      return;
    }
    saving.value = true;
    banner.value = "";
    errors.value = {};
    const result = await call<SaveResponse>(
      "PUT",
      chatPath(chatID, `/settings/${encodeURIComponent(spec.feature)}`),
      request.body,
      { "If-Match": request.ifMatch },
    );
    saving.value = false;
    // The group page would otherwise reopen this feature with the old values and etag.
    forgetChat(chatID);
    if (result.ok) {
      form.value = initialForm(result.data);
      return;
    }
    switch (errorKind(result)) {
      case "forbidden":
        navigate({ type: "claim", chatID });
        break;
      case "invalid":
        errors.value = result.fields ?? {};
        // Focus lands after the render that re-enables the controls.
        requestAnimationFrame(() => document.querySelector<HTMLElement>('.settings-field [aria-invalid="true"]')?.focus());
        break;
      default:
        banner.value = result.message;
    }
  }

  useMainButton(changed.value ? { text: text.save, onClick: save, progress: saving.value } : undefined);

  return (
    <>
      {banner.value && <Banner message={banner.value} />}
      <PageTitle>{spec.title}</PageTitle>
      <SpecForm
        spec={spec}
        values={form.value.edited}
        saved={form.value.saved}
        errors={errors.value}
        disabled={saving.value}
        onChange={(key, value) => {
          form.value = { ...form.value, edited: { ...form.value.edited, [key]: value } };
          if (key in errors.value) {
            const { [key]: _, ...rest } = errors.value;
            errors.value = rest;
          }
        }}
      />
    </>
  );
}
