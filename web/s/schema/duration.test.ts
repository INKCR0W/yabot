import { expect, it } from "vitest";
import { durationPresets, formatDuration } from "./duration";
import type { Language } from "../../shared/lang";
import type { NumericBounds } from "./types";

it.each([
  ["all presets", 60, {}, [60, 120, 180, 300, 600, 900, 1200, 1800, 2700, 3600]],
  ["zero and inclusive maximum", 0, { min: 0, max: 120 }, [0, 60, 120]],
  ["zero preset from a zero minimum", 60, { min: 0, max: 120 }, [0, 60, 120]],
  ["inclusive minimum", 120, { min: 120, max: 300 }, [120, 180, 300]],
  ["step relative to minimum", 180, { min: 30, max: 310, step: 90 }, [120, 180, 300]],
  ["step relative to zero without a minimum", 90, { max: 180, step: 90 }, [90, 180]],
  ["zero step and a non-preset saved value", 90, { min: 60, max: 120, step: 0 }, [60, 90, 120]],
  ["saved value outside bounds", 45, { min: 60, max: 120 }, [45, 60, 120]],
  ["saved value with no matching presets", 95, { min: 91, max: 99 }, [95]],
] satisfies [string, number, NumericBounds, number[]][])(
  "filters duration options for %s",
  (_name, saved, bounds, expected) => {
    expect(durationPresets(saved, bounds)).toEqual(expected);
  },
);

it.each([
  [300, "zh", "5 分钟"],
  [3600, "zh", "1 小时"],
  [90, "zh", "90 秒"],
  [0, "zh", "不冷却（0）"],
  [300, "en", "5 min"],
  [3600, "en", "1 h"],
  [90, "en", "90 s"],
  [0, "en", "No cooldown (0)"],
  [60, "en", "1 min"],
] satisfies [number, Language, string][])(
  "formats %i seconds in %s",
  (seconds, lang, expected) => {
    expect(formatDuration(seconds, lang)).toBe(expected);
  },
);
