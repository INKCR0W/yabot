import type { Language } from "../../shared/lang";
import type { NumericBounds } from "./types";

const minutePresets = [1, 2, 3, 5, 10, 15, 20, 30, 45, 60];
const secondsPerMinute = 60;
const secondsPerHour = 60 * secondsPerMinute;

// The saved value stays selectable even when it is not a preset, so the user can pick it again before saving.
export function durationPresets(savedSeconds: number, { min, max, step = 0 }: NumericBounds): number[] {
  const candidates = minutePresets.map(minutes => minutes * secondsPerMinute);
  if (min === 0) {
    candidates.unshift(0);
  }
  const presets = candidates.filter(seconds =>
    seconds >= (min ?? 0) &&
    seconds <= (max ?? Infinity) &&
    (step === 0 || (seconds - (min ?? 0)) % step === 0)
  );
  if (!presets.includes(savedSeconds)) {
    presets.push(savedSeconds);
  }
  return presets.sort((a, b) => a - b);
}

export function formatDuration(seconds: number, lang: Language): string {
  if (seconds === 0) {
    return lang === "zh" ? "不冷却（0）" : "No cooldown (0)";
  }
  if (seconds % secondsPerHour === 0) {
    const hours = seconds / secondsPerHour;
    return lang === "zh" ? `${hours} 小时` : `${hours} h`;
  }
  if (seconds % secondsPerMinute === 0) {
    const minutes = seconds / secondsPerMinute;
    return lang === "zh" ? `${minutes} 分钟` : `${minutes} min`;
  }
  return lang === "zh" ? `${seconds} 秒` : `${seconds} s`;
}
