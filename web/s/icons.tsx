import type { ComponentChildren } from "preact";

function Icon({ children, size = 24 }: { children: ComponentChildren; size?: number }) {
  return (
    <svg class="settings-icon" width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor"
      stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false">
      {children}
    </svg>
  );
}

export function ChevronRight() {
  return <Icon size={16}><path d="m9 6 6 6-6 6" /></Icon>;
}

export function MinusIcon() {
  return <Icon size={16}><path d="M5 12h14" /></Icon>;
}

export function PlusIcon() {
  return <Icon size={16}><path d="M12 5v14M5 12h14" /></Icon>;
}

export function ChevronDown() {
  return <Icon size={14}><path d="m6 9 6 6 6-6" /></Icon>;
}

export function CheckMark() {
  return <Icon size={18}><path d="m5 12.5 4.5 4.5L19 7.5" /></Icon>;
}

export function LockIcon() {
  return <Icon size={30}><rect x="5" y="11" width="14" height="10" rx="2" /><path d="M8 11V8a4 4 0 0 1 8 0v3" /></Icon>;
}

export function ReloadIcon() {
  return <Icon size={30}><path d="M20 12a8 8 0 1 1-2.34-5.66" /><path d="M20 4v5h-5" /></Icon>;
}

export function CheckIcon() {
  return <Icon size={30}><path d="m5 12.5 4.5 4.5L19 7.5" /></Icon>;
}

export function AlertIcon() {
  return <Icon size={30}><path d="M12 7v6" /><path d="M12 17h.01" /></Icon>;
}

export function GroupIcon() {
  return (
    <Icon size={30}>
      <circle cx="9" cy="9" r="3" /><path d="M3.5 19a5.5 5.5 0 0 1 11 0" />
      <path d="M16 6.5a3 3 0 0 1 0 5.5" /><path d="M17.5 14.5A5.5 5.5 0 0 1 20.5 19" />
    </Icon>
  );
}

export function ListIcon() {
  return <Icon size={30}><path d="M9 6h11M9 12h11M9 18h11" /><path d="M4 6h.01M4 12h.01M4 18h.01" /></Icon>;
}

export function CloseIcon() {
  return <Icon size={22}><path d="M6 6l12 12M18 6 6 18" /></Icon>;
}

export function OpenIcon() {
  return (
    <Icon size={20}>
      <path d="M14 4h6v6" /><path d="M20 4 11 13" /><path d="M18 14v4a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h4" />
    </Icon>
  );
}
