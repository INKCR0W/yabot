import { language } from "../shared/lang";
import type { Language } from "../shared/lang";

const text = {
  zh: {
    newerVersion: "需要新版本",
    decrease: "减少",
    increase: "增加",
    loading: "正在加载",
    readOnly: "只读",
  },
  en: {
    newerVersion: "Needs a newer version",
    decrease: "Decrease",
    increase: "Increase",
    loading: "Loading",
    readOnly: "Read-only",
  },
};

export function settingsText(lang: Language = language()) {
  return text[lang];
}
