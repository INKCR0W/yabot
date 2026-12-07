import type { SettingsValues } from "./schema/types";

export type FormState = { etag: string; saved: SettingsValues; edited: SettingsValues };
export type SaveResponse = { etag: string; values: SettingsValues };

export function initialForm({ etag, values }: SaveResponse): FormState {
  return { etag, saved: values, edited: values };
}

// Returns only the keys whose edited value differs from the saved one.
export function changedValues(saved: SettingsValues, edited: SettingsValues): Record<string, unknown> {
  const patch: Record<string, unknown> = {};
  for (const [key, value] of Object.entries(edited)) {
    if (!Object.is(value, saved[key])) {
      patch[key] = value;
    }
  }
  return patch;
}

export function saveRequest(form: FormState): { ifMatch: string; body: Record<string, unknown> } | undefined {
  const body = changedValues(form.saved, form.edited);
  return Object.keys(body).length > 0 ? { ifMatch: form.etag, body } : undefined;
}

export function applySaved(response: SaveResponse): FormState {
  return initialForm(response);
}
