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
        <p><PolicyText parts={text.contact} /></p>

        <h2>{text.scope.heading}</h2>
        <p>{text.scope.body}</p>

        <h2>{text.verification.heading}</h2>
        <p><PolicyText parts={text.verification.intro} /></p>
        <p>{text.verification.details}</p>

        <h2>{text.adBlocking.heading}</h2>
        {text.adBlocking.paragraphs.map(paragraph => <p key={paragraph}>{paragraph}</p>)}

        <h2>{text.retention.heading}</h2>
        <p>{text.retention.intro}</p>
        {text.retention.categories.map(({ heading, body }) => (
          <Fragment key={heading}>
            <h3>{heading}</h3>
            <p>{body}</p>
          </Fragment>
        ))}
        <p>{text.retention.details}</p>

        <h2>{text.deletion.heading}</h2>
        <ul>
          {text.deletion.items.map((item, index) => (
            <li key={index}><PolicyText parts={item} /></li>
          ))}
        </ul>

        <h2>{text.limits.heading}</h2>
        <ul>
          {text.limits.items.map((item) => <li key={item}>{item}</li>)}
        </ul>
      </div>
    </>
  );
}
