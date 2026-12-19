import { useSignal } from "@preact/signals";
import { useId } from "preact/hooks";
import { tg } from "../../shared/tg";
import { Banner, Cell, Section, Skeleton, Switch } from "../components";
import { CheckMark } from "../icons";
import { call, saving } from "../store";
import { settingsText } from "../text";
import { PageTitle } from "./common";
import { MaintainerLoadError, useMaintainerLoad } from "./maintainer";

type Channel = "stable" | "edge";
type Updates = { version: string; channel: Channel; automatic: boolean; enabled: boolean };

const updatesPath = "/api/v1/maintainer/updates";

export function UpdatesPage() {
  const text = settingsText();
  const banner = useSignal("");
  const switchID = useId();
  const { load, reload } = useMaintainerLoad<Updates>(updatesPath);
  const state = load.value;
  if (state.status === "loading") {
    return <Skeleton rows={3} />;
  }
  if (state.status === "error") {
    return <MaintainerLoadError failure={state} onRetry={reload} />;
  }
  const data = state.data;

  async function choose(channel: Channel) {
    if (saving.value || channel === data.channel) {
      return;
    }
    if (channel === "edge" && !await tg.showPopup({
      title: text.edgeTitle, message: text.edgeMessage, cancelText: text.cancel, confirmText: text.useEdge,
    })) {
      return;
    }
    await save({ channel });
  }

  async function save(change: { channel: Channel } | { automatic: boolean }) {
    saving.value = true;
    banner.value = "";
    const result = await call<Updates>("PUT", updatesPath, change);
    saving.value = false;
    if (result.ok) {
      load.value = { status: "ready", data: result.data };
    } else if (result.status === 403) {
      load.value = { status: "error", message: result.message, httpStatus: 403 };
    } else {
      banner.value = result.message;
    }
  }

  const choice = (channel: Channel, title: string, subtitle: string) => (
    <Cell
      title={title}
      subtitle={subtitle}
      value={channel === data.channel ? <span class="settings-menu-check"><CheckMark /></span> : undefined}
      current={channel === data.channel}
      disabled={saving.value}
      onClick={() => void choose(channel)}
    />
  );
  return (
    <>
      {banner.value && <Banner message={banner.value} reveal />}
      <PageTitle>{text.updates}</PageTitle>
      <Section footer={data.enabled ? undefined : text.updatesOff}>
        <Cell title={text.runningVersion} value={data.version} />
      </Section>
      {data.enabled && (
        <>
          <Section header={text.updateChannel} footer={data.automatic ? undefined : text.updatesFooter}>
            {choice("stable", text.stableChannel, text.stableChannelInfo)}
            {choice("edge", text.edgeChannel, text.edgeChannelInfo)}
          </Section>
          <Section footer={text.automaticUpdatesFooter}>
            <Cell
              title={<label htmlFor={switchID}>{text.automaticUpdates}</label>}
              value={
                <Switch
                  id={switchID}
                  checked={data.automatic}
                  disabled={saving.value}
                  onChange={automatic => void save({ automatic })}
                />
              }
            />
          </Section>
        </>
      )}
    </>
  );
}
