import { useSignal } from "@preact/signals";
import { Banner, Cell, Section } from "../components";
import { CheckMark } from "../icons";
import { choiceLabel, languageChoices, saveLanguage } from "../language";
import type { LanguageChoice } from "../language";
import { languageSaved } from "../shown";
import { saving, useNavigate } from "../store";
import { settingsText } from "../text";
import { PageTitle } from "./common";

export function LanguagePage({ current }: { current: LanguageChoice }) {
  const text = settingsText();
  const navigate = useNavigate();
  const banner = useSignal("");

  async function choose(choice: LanguageChoice) {
    if (saving.value) {
      return;
    }
    if (choice === current) {
      navigate({ type: "pop" });
      return;
    }
    saving.value = true;
    banner.value = "";
    const result = await saveLanguage(choice);
    saving.value = false;
    if (result.ok) {
      languageSaved(choice);
      navigate({ type: "pop" });
    } else {
      banner.value = result.message;
    }
  }

  return (
    <>
      {banner.value && <Banner message={banner.value} />}
      <PageTitle>{text.language}</PageTitle>
      <Section>
        {languageChoices.map((choice) => (
          <Cell
            key={choice}
            title={choiceLabel(choice, text)}
            value={choice === current ? <span class="settings-menu-check"><CheckMark /></span> : undefined}
            current={choice === current}
            disabled={saving.value}
            onClick={() => void choose(choice)}
          />
        ))}
      </Section>
    </>
  );
}
