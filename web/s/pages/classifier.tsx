import { useSignal } from "@preact/signals";
import type { Signal } from "@preact/signals";
import { useId } from "preact/hooks";
import { Banner, Cell, Section, Skeleton, Switch, TextArea, TextInput } from "../components";
import { language } from "../../shared/lang";
import { adPartText } from "../ads";
import type { AdPart } from "../ads";
import { useMainButton } from "../main-button";
import { call } from "../store";
import { settingsText } from "../text";
import { PageTitle } from "./common";
import { MaintainerLoadError, useMaintainerLoad } from "./maintainer";

type Status = { available: boolean; model: string; review: boolean };
type Verdict = "yes" | "no" | "unsure";
type Judgment = { ad_score: number; adult: boolean; adult_score: number } &
  ({ ad: "yes" | "unsure"; part: AdPart } | { ad: "no" });
type TestResult = { check: Judgment; review: Judgment | null; review_failed: boolean; elapsed_ms: number };

const classifierPath = "/api/v1/maintainer/classifier";
const messageLimit = 4096;
const senderLimit = 256;
// Longer than the server takes at most for a check and an AI review.
const testTimeoutMs = 45_000;

const tones: Record<Verdict, string> = { yes: "warn", no: "ok", unsure: "muted" };

export function ClassifierPage() {
  const text = settingsText();
  const switchID = useId();
  const { load, reload } = useMaintainerLoad<Status>(classifierPath);
  const message = useSignal("");
  const name = useSignal("");
  const bio = useSignal("");
  const alwaysReview = useSignal(false);
  const testing = useSignal(false);
  const result = useSignal<TestResult | undefined>(undefined);
  const banner = useSignal("");
  const state = load.value;
  const status = state.status === "ready" ? state.data : undefined;

  // A result must not stay next to input that it does not belong to.
  function change<T>(input: Signal<T>) {
    return (value: T) => {
      input.value = value;
      result.value = undefined;
      banner.value = "";
    };
  }

  async function test() {
    if (testing.value || message.value.trim() === "") {
      return;
    }
    testing.value = true;
    result.value = undefined;
    banner.value = "";
    const answer = await call<TestResult>("POST", `${classifierPath}/test`, {
      text: message.value, name: name.value, bio: bio.value, always_review: alwaysReview.value,
    }, { timeoutMs: testTimeoutMs });
    testing.value = false;
    if (answer.ok) {
      result.value = answer.data;
    } else if (answer.status === 403) {
      load.value = { status: "error", message: answer.message, httpStatus: 403 };
    } else {
      banner.value = answer.status >= 500 ? text.classifierFailed : answer.message;
    }
  }

  useMainButton(status?.available
    ? { text: text.classifierTest, onClick: test, disabled: message.value.trim() === "", progress: testing.value }
    : status && { text: text.retry, onClick: reload });

  if (state.status === "loading") {
    return <Skeleton rows={3} />;
  }
  if (state.status === "error") {
    return <MaintainerLoadError failure={state} onRetry={reload} />;
  }
  const { available, model, review } = state.data;
  return (
    <>
      {banner.value && <Banner message={banner.value} reveal />}
      <PageTitle>{text.classifier}</PageTitle>
      <Section header={text.classifierService}>
        <Cell title={text.classifierStatus} value={available ? text.classifierWorking : text.classifierDown} />
        {available && <Cell title={text.classifierModel} value={model} />}
        {available && <Cell title={text.aiReview} value={review ? text.configured : text.notConfigured} />}
      </Section>
      {available && (
        <Section header={text.classifierTest} footer={text.classifierTestFooter}>
          <TextArea label={text.message} placeholder={text.message} value={message.value} maxLength={messageLimit}
            disabled={testing.value} onChange={change(message)} />
          <TextInput label={text.senderName} placeholder={text.senderName} value={name.value} maxLength={senderLimit}
            disabled={testing.value} onChange={change(name)} />
          <TextInput label={text.senderBio} placeholder={text.senderBio} value={bio.value} maxLength={senderLimit}
            disabled={testing.value} onChange={change(bio)} />
          <Cell
            title={<label htmlFor={switchID}>{text.alwaysReview}</label>}
            value={<Switch id={switchID} checked={alwaysReview.value} disabled={testing.value}
              onChange={change(alwaysReview)} />}
          />
        </Section>
      )}
      {available && result.value && <TestResultSection result={result.value} hasReview={review} />}
    </>
  );
}

function TestResultSection({ result, hasReview }: { result: TestResult; hasReview: boolean }) {
  const { check, review, review_failed, elapsed_ms } = result;
  const text = settingsText();
  const final = review ?? check;
  // Only a score of exactly 1 may read as certain.
  const judged = (label: string, score: number) => `${label} · ${(score < 1 ? Math.min(score, 0.99) : 1).toFixed(2)}`;
  return (
    <div role="status">
      <Section header={text.testResult}>
        <Cell title={text.verdict} value={<span class="settings-badge" data-tone={tones[final.ad]}>{text.verdicts[final.ad]}</span>} />
        {final.ad !== "no" && <Cell title={text.adPart} value={adPartText(final.part, language())} />}
        <Cell title={text.localModel} value={judged(
          check.ad === "unsure" && hasReview ? text.leftToReview : text.verdicts[check.ad], check.ad_score)} />
        <Cell title={text.afterReview} value={review
          ? judged(text.verdicts[review.ad], review.ad_score)
          : !review_failed ? text.reviewUnused : hasReview ? text.reviewFailed : text.notConfigured} />
        <Cell title={text.adultContent} value={judged(final.adult ? text.yes : text.no, final.adult_score)} />
        <Cell title={text.elapsed} value={text.seconds((elapsed_ms / 1000).toFixed(2))} />
      </Section>
    </div>
  );
}
