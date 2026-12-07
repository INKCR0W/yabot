import { useSignal } from "@preact/signals";
import { useLayoutEffect } from "preact/hooks";
import type { FieldError } from "../../shared/api";
import { Banner } from "../components";
import { errorKind } from "../errors";
import { useMainButton } from "../main-button";
import { applySaved, initialForm, saveRequest } from "../patch";
import type { SaveResponse } from "../patch";
import { SpecForm } from "../schema/renderer";
import type { RenderedSpec } from "../schema/types";
import { call, chatPath, draft, saving, useNavigate } from "../store";
import { settingsText } from "../text";
import { PageTitle } from "./common";

export function FeaturePage({ chatID, spec }: { chatID: number; spec: RenderedSpec }) {
  const text = settingsText();
  const navigate = useNavigate();
  const form = useSignal(initialForm(spec));
  const errors = useSignal<Record<string, FieldError>>({});
  const banner = useSignal("");

  const pending = saveRequest(form.value);
  const changed = pending !== undefined;

  useLayoutEffect(() => {
    draft.value = form;
    return () => {
      if (draft.value === form) {
        draft.value = undefined;
      }
    };
  }, []);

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
    if (result.ok) {
      form.value = applySaved(result.data);
      return;
    }
    switch (errorKind(result)) {
      case "forbidden":
        navigate({ type: "claim", chatID });
        break;
      case "invalid":
        errors.value = result.fields ?? {};
        break;
      default:
        banner.value = result.message;
    }
  }

  useMainButton(changed ? { text: text.save, onClick: save, progress: saving.value } : undefined);

  return (
    <>
      {banner.value && <Banner message={banner.value} />}
      <PageTitle>{spec.title}</PageTitle>
      <SpecForm
        spec={spec}
        values={form.value.edited}
        errors={errors.value}
        disabled={saving.value}
        onChange={(key, value) => {
          form.value = { ...form.value, edited: { ...form.value.edited, [key]: value } };
        }}
      />
    </>
  );
}
