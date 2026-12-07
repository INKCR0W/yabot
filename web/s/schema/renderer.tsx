import { useId } from "preact/hooks";
import type { FieldError } from "../../shared/api";
import { language } from "../../shared/lang";
import type { Language } from "../../shared/lang";
import { DurationSelect, Section, Select, Stepper, Switch } from "../components";
import { settingsText } from "../text";
import { groupFields } from "./groups";
import type { Field, RenderedSpec, SettingsValues, SettingValue } from "./types";

export type SpecFormProps = {
  spec: RenderedSpec;
  values: SettingsValues;
  saved: SettingsValues;
  errors?: Readonly<Record<string, FieldError | undefined>>;
  disabled?: boolean;
  onChange: (key: string, value: SettingValue) => void;
};

type FieldRowProps = {
  field: Field;
  current: unknown;
  saved: unknown;
  error?: FieldError;
  disabled?: boolean;
  lang: Language;
  onChange: (value: SettingValue) => void;
};

function FieldRow({ field, current, saved, error, disabled, lang, onChange }: FieldRowProps) {
  const id = useId();
  const helpID = `${id}-help`;
  const errorID = `${id}-error`;
  const describedBy = [field.help ? helpID : "", error ? errorID : ""].filter(Boolean).join(" ") || undefined;
  const labelID = `${id}-label`;
  const controlProps = { id, describedBy, invalid: Boolean(error), disabled, onChange };
  let control;

  switch (field.type) {
    case "bool":
      control = <Switch {...controlProps} checked={typeof current === "boolean" ? current : field.default} />;
      break;
    case "int":
      control = (
        <Stepper
          {...controlProps}
          lang={lang}
          label={field.label}
          value={typeof current === "number" || typeof current === "string" ? current : field.default}
          step={field.step}
        />
      );
      break;
    case "enum":
      control = (
        <Select
          {...controlProps}
          labelledBy={labelID}
          value={typeof current === "string" ? current : field.default}
          options={field.options}
        />
      );
      break;
    case "duration":
      control = (
        <DurationSelect
          {...controlProps}
          labelledBy={labelID}
          lang={lang}
          value={typeof current === "number" ? current : field.default}
          saved={typeof saved === "number" ? saved : field.default}
          min={field.min}
          max={field.max}
          step={field.step}
        />
      );
      break;
    case "unknown":
      control = settingsText(lang).newerVersion;
      break;
    default: {
      const unhandled: never = field;
      return unhandled;
    }
  }

  return (
    <div class="settings-field">
      <div class="settings-field-row">
        {field.type === "unknown"
          ? <span class="settings-field-label">{field.label}</span>
          : <label class="settings-field-label" id={labelID} for={id}>{field.label}</label>}
        <div class="settings-field-control">{control}</div>
      </div>
      {field.help && <div id={helpID} class="settings-field-help">{field.help}</div>}
      {error && <div id={errorID} class="settings-field-error">{error.message}</div>}
    </div>
  );
}

export function SpecForm({ spec, values, saved, errors, disabled, onChange }: SpecFormProps) {
  const lang = language();
  return (
    <>
      {groupFields(spec).map(group => (
        <Section key={group.id ?? ""} header={group.title}>
          {group.fields.map(field => (
            <FieldRow
              key={field.key}
              field={field}
              current={values[field.key]}
              saved={saved[field.key]}
              error={errors?.[field.key]}
              disabled={disabled}
              lang={lang}
              onChange={value => onChange(field.key, value)}
            />
          ))}
        </Section>
      ))}
    </>
  );
}
