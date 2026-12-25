import { useComputed, useSignal } from "@preact/signals";
import type { Signal } from "@preact/signals";
import type { FieldError } from "../../shared/api";
import { Banner, Cell, Section } from "../components";
import { errorKind } from "../errors";
import { useMainButton } from "../main-button";
import { initialForm, saveRequest } from "../patch";
import type { FormState, SaveResponse } from "../patch";
import { SpecForm } from "../schema/renderer";
import type { RenderedSpec } from "../schema/types";
import { settingsSaved } from "../shown";
import { call, chatPath, saving, useLoad, useNavigate, useUnsavedChanges } from "../store";
import { settingsText } from "../text";
import { PageTitle } from "./common";

type Allowlist = "operators" | "managers";

const allowlists: Partial<Record<string, Allowlist>> = { commands: "operators", access: "managers" };

function AllowlistSection({ chatID, list }: { chatID: number; list: Allowlist }) {
  const text = settingsText();
  const navigate = useNavigate();
  const { load } = useLoad(() => call<{ total: number }>("GET", chatPath(chatID, `/${list}`)), chatID);
  const state = load.value;
  return (
    <Section footer={list === "managers" ? text.managersFooter : undefined}>
      <Cell title={text[list]} value={state.status === "ready" ? text.peopleCount(state.data.total) : undefined} chevron
        disabled={saving.value} onClick={() => navigate({ type: "push", page: { kind: "lists", chatID, list } })} />
    </Section>
  );
}

export function FeaturePage({ chatID, spec, form }: { chatID: number; spec: RenderedSpec; form: Signal<FormState> }) {
  const text = settingsText();
  const navigate = useNavigate();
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
      { headers: { "If-Match": request.ifMatch } },
    );
    saving.value = false;
    if (result.ok) {
      settingsSaved(chatID, spec.feature, result.data);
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
        settingsSaved(chatID, spec.feature, undefined);
        banner.value = result.message;
    }
  }

  const allowlist = allowlists[spec.feature];
  useMainButton(changed.value ? { text: text.save, onClick: save, progress: saving.value } : undefined);

  return (
    <>
      {banner.value && <Banner message={banner.value} reveal />}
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
      {allowlist && <AllowlistSection chatID={chatID} list={allowlist} />}
    </>
  );
}
