import { Fragment } from "preact";
import { language } from "../../shared/lang";
import { tg } from "../../shared/tg";
import { policy } from "../privacy-text";
import { PageTitle } from "./common";

type Inline = string | { strong: string } | { label: string; url: string };

function PolicyText({ parts }: { parts: readonly Inline[] }) {
  return parts.map((part, index) => {
    if (typeof part === "string") {
      return <Fragment key={index}>{part}</Fragment>;
    }
    if ("strong" in part) {
      return <strong key={index}>{part.strong}</strong>;
    }
    return (
      <a key={index} href={part.url} target="_blank" rel="noopener noreferrer"
        onClick={(event) => {
          event.preventDefault();
          tg.openLink(part.url);
        }}>
        {part.label}
      </a>
    );
  });
}

export function PrivacyPage() {
  const text = policy[language()];
  return (
    <>
      <PageTitle>{text.title}</PageTitle>
      <div class="settings-prose">
        <p>{text.effectiveDate}</p>
        <p>{text.intro}</p>
        {text.sections.map(({ heading, paragraphs }) => (
          <Fragment key={heading}>
            <h2>{heading}</h2>
            {paragraphs.map((parts, index) => <p key={index}><PolicyText parts={parts} /></p>)}
          </Fragment>
        ))}
      </div>
    </>
  );
}
