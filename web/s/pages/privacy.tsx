import { useSignal } from "@preact/signals";
import { useEffect } from "preact/hooks";
import { request } from "../../shared/api";
import { language } from "../../shared/lang";
import { tg } from "../../shared/tg";
import { Cell, Section, Skeleton } from "../components";
import { ChevronRight } from "../icons";
import { PageTitle } from "./common";

type Verifier = { kind: string; name: string; data: string; policy_url: string };
type Privacy = { data: string[]; verifiers: Verifier[] };
type Load = { status: "loading" } | { status: "error" } | { status: "ready"; data: Privacy };
type Category = { label: string; retention: string };

export const policy = {
  zh: {
    title: "YaBot 隐私政策",
    body: [
      "YaBot 是 Telegram 群管理机器人，负责核验入群申请和管理群黑名单。",
      "YaBot 会收到所在群的消息，但只处理发给它的命令，不保存其他内容。",
      "不保存：Telegram 登录数据、验证令牌、个人简介、头像和名字。名单里显示的名字在打开页面时向 Telegram 查询，不保存。",
      "保存：群名，用于在设置页显示；黑名单和命令白名单只保存用户 ID 和添加时间。只要你仍是 bot 所在群的群主，就会保存你的群主身份。在设置里选了界面语言的话，会保存你的用户 ID 和所选语言。",
      "bot 退群或群迁移后，群数据保留 30 天。备份保留 7 天；如果从备份恢复服务，你在备份之后删除的数据可能会回来，需要重新删除一次。",
      "服务日志里可能有你的用户 ID 和 IP 地址，保留 30 天。",
      "在设置页的“我的数据”里可以删除你的数据。群主可以删除本群的全部数据。",
      "申请人的 Telegram 客户端不支持审核 bot 时，YaBot 会私信申请人验证链接。",
      "Cloudflare 是数据处理方，为入群验证提供服务。",
    ],
    stored: "保存的数据",
    verifiers: "验证服务",
    policyLink: "政策",
    unavailable: "暂时无法加载",
    categories: {
      guard_history: { label: "入群验证记录", retention: "每群可设，最长 30 天" },
      settings_audit: { label: "设置修改记录", retention: "保存 90 天" },
      chats_owner: { label: "群主身份", retention: "只要你仍是群主" },
      chat_lists: { label: "黑名单与命令白名单", retention: "直到被移除或本群数据被删除" },
      language_preference: { label: "语言偏好", retention: "直到改回跟随 Telegram 或删除我的数据" },
    } as Record<string, Category | undefined>,
  },
  en: {
    title: "YaBot Privacy Policy",
    body: [
      "YaBot is a Telegram group bot that verifies join requests and manages group blacklists.",
      "YaBot receives messages in its groups, but only handles commands sent to it and stores nothing else.",
      "Not stored: Telegram login data, verification tokens, bios, profile photos and names. Names shown in lists are fetched from Telegram when the page opens and are not stored.",
      "Stored: group titles, to show them in settings; blacklists and command allowlists keep only user IDs and when they were added. Your owner identity is kept for as long as you own a group the bot is in. If you choose an app language in settings, your user ID and that language are stored.",
      "After the bot leaves a group or the group migrates, its data is kept for 30 days. Backups are kept for 7 days; if the service is restored from a backup, data you deleted after that backup may come back and you need to delete it again.",
      "Service logs may contain your user ID and IP address and are kept for 30 days.",
      "You can delete your data under “My data” in settings. Group owners can delete all data of their group.",
      "If an applicant's Telegram app can't use the join request bot, YaBot sends them a verification link in private chat.",
      "Cloudflare is a data processor that provides join request verification.",
    ],
    stored: "Data stored",
    verifiers: "Verification services",
    policyLink: "Policy",
    unavailable: "Can't load right now",
    categories: {
      guard_history: { label: "Join request verification records", retention: "Set per group, up to 30 days" },
      settings_audit: { label: "Settings change records", retention: "Kept for 90 days" },
      chats_owner: { label: "Group owner identity", retention: "While you own the group" },
      chat_lists: { label: "Blacklists and command allowlists", retention: "Until removed or the group data is deleted" },
      language_preference: { label: "Language preference", retention: "Until you switch back to Follow Telegram or delete your data" },
    } as Record<string, Category | undefined>,
  },
};

function PolicyLink({ url, label }: { url: string; label: string }) {
  if (!url.startsWith("https://")) {
    return null;
  }
  return (
    <a class="settings-link" href={url} target="_blank" rel="noopener noreferrer"
      onClick={(event) => {
        event.preventDefault();
        tg.openLink(url);
      }}>
      {label}<ChevronRight />
    </a>
  );
}

export function PrivacyPage() {
  const text = policy[language()];
  const load = useSignal<Load>({ status: "loading" });

  useEffect(() => {
    void request<Privacy>("GET", "/api/v1/privacy").then((result) => {
      load.value = result.ok ? { status: "ready", data: result.data } : { status: "error" };
    });
  }, []);

  const state = load.value;
  const unavailable = <Cell title={<span class="settings-muted">{text.unavailable}</span>} />;
  let stored = unavailable;
  let verifiers = unavailable;
  if (state.status === "ready") {
    stored = (
      <>
        {state.data.data.map((code) => {
          const category = text.categories[code];
          return category && <Cell key={code} title={category.label} subtitle={category.retention} />;
        })}
      </>
    );
    verifiers = (
      <>
        {state.data.verifiers.map((verifier) => (
          <Cell key={verifier.kind} title={verifier.name} subtitle={verifier.data}
            value={<PolicyLink url={verifier.policy_url} label={text.policyLink} />} />
        ))}
      </>
    );
  }

  return (
    <>
      <PageTitle>{text.title}</PageTitle>
      <div class="settings-prose">
        {text.body.map((paragraph) => <p key={paragraph}>{paragraph}</p>)}
      </div>
      {state.status === "loading"
        ? <Skeleton rows={3} />
        : (
          <>
            <Section header={text.stored}>{stored}</Section>
            {(state.status === "error" || state.data.verifiers.length > 0) && (
              <Section header={text.verifiers}>{verifiers}</Section>
            )}
          </>
        )}
    </>
  );
}
