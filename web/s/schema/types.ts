export type SettingsResponse = {
  schema_version: number;
  specs: RenderedSpec[];
};

export type RenderedSpec = {
  feature: string;
  title: string;
  groups: RenderedGroup[];
  fields: RawField[];
  values: SettingsValues;
  etag: string;
};

export type RenderedGroup = { id: string; title: string };
export type SettingsValues = Readonly<Record<string, unknown>>;
export type SettingValue = boolean | number | string;
export type FieldOption = { value: string; label: string };
export type NumericBounds = { min?: number; max?: number; step?: number };

type FieldMetadata = {
  key: string;
  label: string;
  group: string;
  help?: string;
};

export type RawField = FieldMetadata & NumericBounds & {
  type: string;
  default: unknown;
  options?: FieldOption[];
  visible_if?: unknown;
};

export type Field = FieldMetadata & (
  | { type: "bool"; default: boolean }
  | ({ type: "int"; default: number } & NumericBounds)
  | { type: "enum"; default: string; options: FieldOption[] }
  | ({ type: "duration"; default: number } & NumericBounds)
  | { type: "unknown"; originalType: string }
);

export function parseField(raw: RawField): Field {
  const { key, label, group, help, min, max, step } = raw;
  const metadata = { key, label, group, help };
  switch (raw.type) {
    case "bool":
      return { ...metadata, type: raw.type, default: raw.default as boolean };
    case "int":
    case "duration":
      return { ...metadata, type: raw.type, default: raw.default as number, min, max, step };
    case "enum":
      return { ...metadata, type: raw.type, default: raw.default as string, options: raw.options ?? [] };
    default:
      return { ...metadata, type: "unknown", originalType: raw.type };
  }
}
