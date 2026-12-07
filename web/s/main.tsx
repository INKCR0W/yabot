import { useSignal } from "@preact/signals";
import { render } from "preact";
import "../shared/theme.css";
import { tg } from "../shared/tg";
import { Banner, Cell, FullPage, Section, Skeleton, TextArea, TextInput } from "./components";
import { SpecForm } from "./schema/renderer";
import type { RenderedSpec, SettingsValues } from "./schema/types";
import { settingsText } from "./text";
import "./styles.css";

const sample: RenderedSpec = {
  feature: "guard",
  title: "入群验证",
  groups: [
    { id: "verification", title: "验证流程" },
    { id: "handling", title: "申请处理" },
  ],
  fields: [
    {
      key: "enabled", type: "bool", group: "verification", label: "要求验证", default: true,
      help: "关闭后，入群申请交由管理员审核。只要 bot 有处理申请的权限，黑名单中的申请人仍会被拒绝。",
    },
    {
      key: "verifier", type: "enum", group: "verification", label: "验证服务", default: "turnstile",
      help: "选择申请人完成入群验证时使用的服务。",
      options: [{ value: "turnstile", label: "Cloudflare Turnstile" }],
    },
    {
      key: "timeout", type: "duration", group: "verification", label: "验证时限", default: 300,
      help: "从 Telegram 成功为申请人拉起验证页面时开始计时，页面加载也算在内。",
      min: 60, max: 1800,
    },
    {
      key: "max_attempts", type: "int", group: "verification", label: "尝试次数上限", default: 3,
      help: "设置每次入群申请可以尝试验证的次数。",
      min: 1, max: 5,
    },
    {
      key: "retry_cooldown", type: "duration", group: "handling", label: "重新申请冷却时间", default: 600,
      help: "验证开启时，因验证失败、用完次数或超时而被拒绝后，这段时间内再次申请会被直接拒绝。按“无法验证时”的设置被拒绝，不会触发冷却。设为 0 可关闭冷却。",
      min: 0, max: 3600, step: 300,
    },
  ],
  values: { enabled: true, verifier: "turnstile", timeout: 300, max_attempts: 6, retry_cooldown: 0 },
  etag: "preview",
};

function Showcase() {
  const values = useSignal<SettingsValues>(sample.values);
  const readOnly = useSignal(false);
  const channel = useSignal("@yabot_status");
  const announcement = useSignal("");
  const text = settingsText("zh");

  return (
    <main class="app">
      <Section>
        <Cell title={sample.title} value={readOnly.value ? text.readOnly : undefined} chevron
          onClick={() => { readOnly.value = !readOnly.value; }} />
      </Section>
      <Banner message="设置已被其他人修改，请刷新后重试。" />
      <SpecForm
        spec={sample}
        values={values.value}
        errors={values.value.max_attempts === 6
          ? { max_attempts: { code: "invalid_value", message: "取值范围是 1 到 5。" } }
          : undefined}
        disabled={readOnly.value}
        onChange={(key, value) => { values.value = { ...values.value, [key]: value }; }}
      />
      <Section header="故障推送" footer="@频道名或数字 ID，留空则不推送。">
        <TextInput label="状态频道" value={channel.value}
          error={channel.value === "@yabot_status" ? "找不到这个频道，或 bot 没有在频道里发消息的权限。" : undefined}
          onChange={value => { channel.value = value; }} />
      </Section>
      <Section header="公告">
        <TextArea label="新公告" value={announcement.value} placeholder="纯文本，发给所有群主和状态频道"
          maxLength={4096} onChange={value => { announcement.value = value; }} />
      </Section>
      <Skeleton lang="zh" />
      <FullPage icon="↻" title="请重新打开" message="登录已过期，请从 bot 重新打开。" />
    </main>
  );
}

const root = document.getElementById("app");
if (root) {
  render(import.meta.env.DEV ? <Showcase /> : <main class="app">YaBot</main>, root);
}
tg.setHeaderColor("secondary_bg_color");
tg.setBackgroundColor("secondary_bg_color");
tg.ready();
