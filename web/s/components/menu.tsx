import type { TargetedKeyboardEvent } from "preact";
import { useEffect, useId, useLayoutEffect, useRef, useState } from "preact/hooks";
import { CheckMark, ChevronDown } from "../icons";

export type MenuOption = { value: string; label: string };

type MenuSelectProps = {
  id?: string;
  // The field label; the trigger's name becomes "<label> <current value>".
  labelledBy?: string;
  describedBy?: string;
  invalid?: boolean;
  disabled?: boolean;
  value: string;
  options: readonly MenuOption[];
  onChange: (value: string) => void;
};

type Placement = { top: number; left: number; above: boolean };

const viewportMarginPx = 8;
const triggerGapPx = 4;

function placeMenu(trigger: DOMRect, menuWidth: number, menuHeight: number): Placement {
  const spaceBelow = innerHeight - trigger.bottom - viewportMarginPx;
  const spaceAbove = trigger.top - viewportMarginPx;
  const above = menuHeight > spaceBelow && spaceAbove > spaceBelow;
  const top = above
    ? Math.max(viewportMarginPx, trigger.top - triggerGapPx - menuHeight)
    : Math.min(trigger.bottom + triggerGapPx, innerHeight - viewportMarginPx - menuHeight);
  const maxLeft = innerWidth - viewportMarginPx - menuWidth;
  const left = Math.max(viewportMarginPx, Math.min(trigger.right - menuWidth, maxLeft));
  return { top, left, above };
}

export function MenuSelect({ id, labelledBy, describedBy, invalid, disabled, value, options, onChange }: MenuSelectProps) {
  const listID = useId();
  const valueID = `${listID}-value`;
  const trigger = useRef<HTMLButtonElement>(null);
  const menu = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  const [active, setActive] = useState(0);
  const [placement, setPlacement] = useState<Placement>();
  const selected = options.findIndex(option => option.value === value);

  function show() {
    if (!disabled) {
      setActive(Math.max(0, selected));
      setOpen(true);
    }
  }

  function close(refocus: boolean) {
    setOpen(false);
    setPlacement(undefined);
    if (refocus) {
      trigger.current?.focus();
    }
  }

  function choose(index: number) {
    if (disabled) {
      return;
    }
    const option = options[index];
    if (option && option.value !== value) {
      onChange(option.value);
    }
    close(true);
  }

  useLayoutEffect(() => {
    const list = menu.current;
    const button = trigger.current;
    if (!open || !list || !button) {
      return;
    }
    setPlacement(placeMenu(button.getBoundingClientRect(), list.offsetWidth, list.offsetHeight));

    const onPointerDown = (event: PointerEvent) => {
      const target = event.target as Node;
      if (!list.contains(target) && !button.contains(target)) {
        close(false);
      }
    };
    const onScroll = (event: Event) => {
      if (event.target !== list) {
        close(false);
      }
    };
    const onResize = () => close(false);
    document.addEventListener("pointerdown", onPointerDown, true);
    document.addEventListener("scroll", onScroll, true);
    addEventListener("resize", onResize);
    return () => {
      document.removeEventListener("pointerdown", onPointerDown, true);
      document.removeEventListener("scroll", onScroll, true);
      removeEventListener("resize", onResize);
    };
  }, [open]);

  useEffect(() => {
    if (disabled && open) {
      close(false);
    }
  }, [disabled]);

  // The menu is hidden while it is measured and cannot take focus until it is placed.
  const placed = placement !== undefined;
  useLayoutEffect(() => {
    if (placed) {
      menu.current?.focus({ preventScroll: true });
    }
  }, [placed]);

  useLayoutEffect(() => {
    if (open) {
      menu.current?.querySelector(`[data-index="${active}"]`)?.scrollIntoView({ block: "nearest" });
    }
  }, [open, active]);

  function onTriggerKeyDown(event: TargetedKeyboardEvent<HTMLButtonElement>) {
    if (event.key === "ArrowDown" || event.key === "ArrowUp") {
      event.preventDefault();
      show();
    }
  }

  function onMenuKeyDown(event: TargetedKeyboardEvent<HTMLDivElement>) {
    const last = options.length - 1;
    const moves: Record<string, number> = {
      ArrowDown: Math.min(last, active + 1),
      ArrowUp: Math.max(0, active - 1),
      Home: 0,
      End: last,
    };
    const move = moves[event.key];
    if (move !== undefined) {
      setActive(move);
    } else if (event.key === "Enter" || event.key === " ") {
      choose(active);
    } else if (event.key === "Tab") {
      // Focus moves back to the trigger first, so the browser continues tabbing from there.
      close(true);
      return;
    } else if (event.key === "Escape") {
      close(true);
    } else {
      return;
    }
    event.preventDefault();
  }

  return (
    <span class="settings-select">
      <button
        ref={trigger}
        id={id}
        type="button"
        class="settings-select-trigger"
        aria-haspopup="listbox"
        aria-labelledby={labelledBy ? `${labelledBy} ${valueID}` : undefined}
        aria-expanded={open}
        aria-controls={open ? listID : undefined}
        aria-describedby={describedBy}
        aria-invalid={invalid}
        disabled={disabled}
        onClick={() => (open ? close(true) : show())}
        onKeyDown={onTriggerKeyDown}
      >
        <span class="settings-select-label" id={valueID}>{options[selected]?.label ?? value}</span>
        <span class="settings-select-chevron"><ChevronDown /></span>
      </button>
      {open && (
        <div
          ref={menu}
          id={listID}
          class="settings-menu"
          role="listbox"
          tabIndex={-1}
          aria-labelledby={labelledBy ?? id}
          aria-activedescendant={`${listID}-${active}`}
          data-above={placement?.above || undefined}
          style={placement ? { top: `${placement.top}px`, left: `${placement.left}px` } : { visibility: "hidden" }}
          onKeyDown={onMenuKeyDown}
        >
          {options.map((option, index) => (
            <div
              key={option.value}
              id={`${listID}-${index}`}
              data-index={index}
              class="settings-menu-option"
              role="option"
              aria-selected={index === selected}
              data-active={index === active || undefined}
              onPointerMove={() => setActive(index)}
              onClick={() => choose(index)}
            >
              <span class="settings-menu-check">{index === selected && <CheckMark />}</span>
              <span>{option.label}</span>
            </div>
          ))}
        </div>
      )}
    </span>
  );
}
