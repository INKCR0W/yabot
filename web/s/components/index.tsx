import type { ComponentChildren, TargetedEvent } from "preact";
import { useId } from "preact/hooks";
import { language } from "../../shared/lang";
import type { Language } from "../../shared/lang";
import { ChevronRight, MinusIcon, PlusIcon } from "../icons";
import { durationPresets, formatDuration } from "../schema/duration";
import type { NumericBounds } from "../schema/types";
import { settingsText } from "../text";
import { MenuSelect } from "./menu";

type SectionProps = {
  header?: string;
  footer?: ComponentChildren;
  children: ComponentChildren;
};

export function Section({ header, footer, children }: SectionProps) {
  return (
    <section class="settings-section">
      {header && <h2 class="settings-section-header">{header}</h2>}
      <div class="settings-section-card">{children}</div>
      {footer != null && <div class="settings-section-footer">{footer}</div>}
    </section>
  );
}

type CellProps = {
  class?: string;
  leading?: ComponentChildren;
  title: ComponentChildren;
  subtitle?: ComponentChildren;
  value?: ComponentChildren;
  chevron?: boolean;
  ellipsis?: boolean;
  tone?: "link" | "danger";
  disabled?: boolean;
  // Marks the selected item in a list of choices for screen readers.
  current?: boolean;
  onClick?: () => void;
};

export function Cell({ class: className, leading, title, subtitle, value, chevron, ellipsis, tone, disabled, current, onClick }: CellProps) {
  const classes = className ? `settings-cell ${className}` : "settings-cell";
  const contents = (
    <>
      {leading}
      <span class="settings-cell-main">
        <span class={ellipsis ? "settings-cell-title settings-ellipsis" : "settings-cell-title"} data-tone={tone}>
          {title}
        </span>
        {subtitle != null && <span class="settings-cell-subtitle">{subtitle}</span>}
      </span>
      {value != null && <span class="settings-cell-value">{value}</span>}
      {chevron && <span class="settings-cell-chevron"><ChevronRight /></span>}
    </>
  );

  if (onClick) {
    return <button class={classes} type="button" disabled={disabled} aria-current={current || undefined} onClick={onClick}>{contents}</button>;
  }
  return <div class={classes}>{contents}</div>;
}

type ControlProps = {
  id?: string;
  labelledBy?: string;
  describedBy?: string;
  invalid?: boolean;
  disabled?: boolean;
};

type SwitchProps = ControlProps & {
  checked: boolean;
  onChange: (checked: boolean) => void;
};

// Associate the visible label with the switch using its id.
export function Switch({ id, describedBy, invalid, disabled, checked, onChange }: SwitchProps) {
  return (
    <button
      id={id}
      class="settings-switch"
      type="button"
      role="switch"
      aria-checked={checked}
      aria-describedby={describedBy}
      aria-invalid={invalid}
      disabled={disabled}
      onClick={() => onChange(!checked)}
    />
  );
}

export { MenuSelect as Select } from "./menu";

type StepperProps = ControlProps & Pick<NumericBounds, "step"> & {
  label: string;
  value: number | string;
  onChange: (value: number | string) => void;
  lang?: Language;
};

function integerDraft(text: string): number | string {
  const number = Number(text);
  return /^-?\d+$/.test(text) && Number.isSafeInteger(number) ? number : text;
}

// Out-of-range values and invalid drafts are submitted as-is; the backend reports them per field.
export function Stepper({ id, describedBy, invalid, disabled, label, value, step, onChange, lang }: StepperProps) {
  const strings = settingsText(lang);
  const numericValue = typeof value === "number" ? value : undefined;
  const buttonsDisabled = disabled || numericValue === undefined;

  function adjust(direction: number) {
    if (numericValue !== undefined) {
      onChange(numericValue + direction * (step || 1));
    }
  }

  return (
    <span class="settings-stepper">
      <button type="button" aria-label={strings.decrease(label)} disabled={buttonsDisabled} onClick={() => adjust(-1)}><MinusIcon /></button>
      <input
        id={id}
        type="text"
        inputMode="numeric"
        aria-describedby={describedBy}
        aria-invalid={invalid}
        disabled={disabled}
        value={value}
        onInput={(event) => onChange(integerDraft(event.currentTarget.value))}
      />
      <button type="button" aria-label={strings.increase(label)} disabled={buttonsDisabled} onClick={() => adjust(1)}><PlusIcon /></button>
    </span>
  );
}

type DurationSelectProps = ControlProps & NumericBounds & {
  value: number;
  saved: number;
  onChange: (seconds: number) => void;
  lang?: Language;
};

export function DurationSelect({ value, saved, min, max, step, lang = language(), onChange, ...control }: DurationSelectProps) {
  const options = durationPresets(saved, { min, max, step }).map((seconds) => ({
    value: String(seconds),
    label: formatDuration(seconds, lang),
  }));

  return <MenuSelect {...control} value={String(value)} options={options} onChange={(option) => onChange(Number(option))} />;
}

type TextFieldProps = ControlProps & {
  label: string;
  hideLabel?: boolean;
  value: string;
  onChange: (value: string) => void;
  placeholder?: string;
  maxLength?: number;
  error?: string;
  inputMode?: string;
};

function TextField({
  id, describedBy, invalid, disabled, label, hideLabel, value, onChange, placeholder, maxLength, error, inputMode, multiline,
}: TextFieldProps & { multiline?: boolean }) {
  const localID = useId();
  const fieldID = id ?? localID;
  const errorID = error ? `${fieldID}-error` : undefined;
  const counterID = maxLength !== undefined ? `${fieldID}-counter` : undefined;
  const description = [describedBy, errorID, counterID].filter(Boolean).join(" ") || undefined;
  const props = {
    id: fieldID,
    value,
    disabled,
    placeholder,
    maxLength,
    inputMode,
    "aria-label": hideLabel ? label : undefined,
    "aria-describedby": description,
    "aria-invalid": invalid || Boolean(error) || undefined,
    onInput: (event: TargetedEvent<HTMLInputElement | HTMLTextAreaElement>) => onChange(event.currentTarget.value),
  };

  return (
    <div class="settings-text-field">
      {!hideLabel && <label class="settings-text-label" htmlFor={fieldID}>{label}</label>}
      {multiline
        ? <textarea class="settings-text-area" {...props} />
        : <input class="settings-text-input" type="text" {...props} />}
      {errorID && <p id={errorID} class="settings-field-error">{error}</p>}
      {counterID && <div id={counterID} class="settings-text-counter">{value.length} / {maxLength}</div>}
    </div>
  );
}

export function TextInput(props: TextFieldProps) {
  return <TextField {...props} />;
}

export function TextArea(props: TextFieldProps) {
  return <TextField {...props} multiline />;
}

function revealBanner(element: HTMLDivElement | null) {
  element?.scrollIntoView({ block: "nearest" });
}

export function Banner({ message, reveal }: { message: string; reveal?: boolean }) {
  return <div class="settings-banner" role="alert" ref={reveal ? revealBanner : undefined}>{message}</div>;
}

export function Skeleton({ rows = 3, lang }: { rows?: number; lang?: Language }) {
  return (
    <div class="settings-skeleton" role="status" aria-label={settingsText(lang).loading}>
      {Array.from({ length: rows }, (_, index) => <span class="settings-skeleton-line" key={index} aria-hidden="true" />)}
    </div>
  );
}

type FullPageProps = {
  icon: ComponentChildren;
  title: string;
  message?: string;
  tone?: "success" | "error" | "muted";
};

export function FullPage({ icon, title, message, tone = "muted" }: FullPageProps) {
  return (
    <div class="settings-full-page">
      <div class="settings-full-page-icon" data-tone={tone} aria-hidden="true">{icon}</div>
      <h1 class="settings-full-page-title">{title}</h1>
      {message && <p class="settings-full-page-message">{message}</p>}
    </div>
  );
}
