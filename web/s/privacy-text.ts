export const policy = {
  zh: {
    title: "YaBot 隐私政策",
    effectiveDate: "生效日期：2026-12-27",
    intro: "YaBot 是 Telegram 群管理机器人。本政策说明 YaBot 及其网页如何处理信息，运行这个 YaBot 的人（下称“我们”）对此负责。文中的“群”也包括频道。",
    sections: [
      {
        heading: "我们处理哪些信息",
        paragraphs: [
          ["我们可能会处理以下信息："],
          [{ strong: "Telegram 账号和资料" }, "，例如 ID、名字、用户名、简介、头像、语言和资料页上的频道等。"],
          [{ strong: "群和消息" }, "，例如群名、设置、名单、成员变动，以及群里和发给 YaBot 的消息等。"],
          [{ strong: "入群验证信息" }, "，例如申请记录、验证结果、IP 地址、浏览器和设备信息等。"],
          [{ strong: "操作和运行记录" }, "，例如管理员的操作、日志和备份等。"],
        ],
      },
      {
        heading: "用来做什么",
        paragraphs: [
          ["这些信息用来运行 YaBot 的功能，例如验证入群申请、管理群和发送通知，也用来拦截广告和滥用行为、排查故障、维护安全和改进 YaBot。消息和资料还可能用来训练识别广告的程序。"],
          ["有些判断由程序自动作出，可能有误。YaBot 可能会据此删除消息、封禁用户或拒绝入群申请等。"],
        ],
      },
      {
        heading: "信息会提供给谁",
        paragraphs: [
          [
            "YaBot 在 Telegram 上运行，相关信息会经过 Telegram。入群验证时，IP 地址、浏览器和设备信息等可能会提供给 Cloudflare，详见",
            { label: "Cloudflare 隐私政策", url: "https://www.cloudflare.com/privacypolicy/" },
            "和",
            { label: "Turnstile 补充说明", url: "https://www.cloudflare.com/turnstile-privacy-policy/" },
            "。",
          ],
          ["消息内容和资料可能会发送给第三方 AI 服务，用来识别广告等内容。服务器、存储等服务商也可能接触到信息。第三方按各自的政策处理收到的信息。"],
          ["群主和获得授权的人可以查看本群的记录和相关用户的资料。"],
        ],
      },
      {
        heading: "保存和删除",
        paragraphs: [
          ["信息通常在实现上述用途所需的期限内保存。"],
          [
            { strong: "删除你的数据：" },
            "在 Telegram 打开与 YaBot 的私聊，点击 Settings，进入“我的数据”，选择“删除我的数据”。",
          ],
          [
            { strong: "删除群数据：" },
            "群主点击 Settings，进入群页面，选择“删除本群数据”，YaBot 会随之退群。如果没有这个选项（例如频道），移出 YaBot 即可。YaBot 被移出群后，群数据通常也会在一段时间后删除。",
          ],
          ["删除后，部分信息可能还会保留一段时间，或在需要时继续保留，例如黑名单和白名单、日志、备份，以及用来改进广告识别的数据等。之后使用 YaBot 或留在使用它的群里，可能会产生新的记录。"],
        ],
      },
      {
        heading: "联系和更新",
        paragraphs: [
          ["如有问题，请通过", { label: "开源仓库的 issue", url: "https://github.com/a0love/yabot/issues" }, " 反馈。"],
          ["本政策可能会更新，当前版本以本页的生效日期为准。"],
        ],
      },
    ],
  },
  en: {
    title: "YaBot Privacy Policy",
    effectiveDate: "Effective date: 2026-12-27",
    intro: "YaBot is a bot for managing Telegram groups. This policy explains how YaBot and its web pages handle information. Whoever runs this YaBot (“we”) is responsible for this. In this policy, “groups” also includes channels.",
    sections: [
      {
        heading: "Information we handle",
        paragraphs: [
          ["We may handle the following information:"],
          [{ strong: "Telegram accounts and profiles" }, ", such as ID, name, username, bio, profile photo, language, and the channel shown on the profile."],
          [{ strong: "Groups and messages" }, ", such as group names, settings, lists, membership changes, and messages in groups or sent to YaBot."],
          [{ strong: "Join verification" }, ", such as join requests, verification results, IP addresses, and browser and device information."],
          [{ strong: "Activity and operation records" }, ", such as what admins do, logs, and backups."],
        ],
      },
      {
        heading: "What we use it for",
        paragraphs: [
          ["We use this information to run YaBot’s features, such as verifying join requests, managing groups, and sending notifications, and also to block ads and abuse, troubleshoot problems, keep the service secure, and improve YaBot. Messages and profiles may also be used to train the program that detects ads."],
          ["Some decisions are made automatically and can be wrong. Based on them, YaBot may, for example, delete messages, ban users, or decline join requests."],
        ],
      },
      {
        heading: "Who receives it",
        paragraphs: [
          [
            "YaBot runs on Telegram, so the information involved passes through Telegram. During join verification, information such as IP addresses and browser and device information may be provided to Cloudflare. See the ",
            { label: "Cloudflare Privacy Policy", url: "https://www.cloudflare.com/privacypolicy/" },
            " and the ",
            { label: "Turnstile Addendum", url: "https://www.cloudflare.com/turnstile-privacy-policy/" },
            ".",
          ],
          ["Message content and profiles may be sent to third-party AI services to detect ads and other unwanted content. Providers of servers, storage, and similar services may also have access to information. Third parties handle what they receive under their own policies."],
          ["Group owners and people they authorize can view their group’s records and the profiles of the users involved."],
        ],
      },
      {
        heading: "Storage and deletion",
        paragraphs: [
          ["Information is usually kept for as long as the purposes above require."],
          [
            { strong: "Delete your data:" },
            " open a private chat with YaBot in Telegram, tap Settings, open “My data”, and select “Delete my data”.",
          ],
          [
            { strong: "Delete a group’s data:" },
            " the group owner taps Settings, opens the group’s page, and selects “Delete group data”. YaBot then leaves the group. If this option is not available, as for channels, remove YaBot instead. After YaBot is removed from a group, the group’s data is usually deleted after some time as well.",
          ],
          ["After deletion, some information may remain for a time or be kept where needed, such as blacklists and allowlists, logs, backups, and data used to improve ad detection. Using YaBot or staying in a group that uses it may create new records."],
        ],
      },
      {
        heading: "Contact and updates",
        paragraphs: [
          ["If you have questions, please open an ", { label: "issue in the open-source repository", url: "https://github.com/a0love/yabot/issues" }, "."],
          ["This policy may be updated. The effective date on this page shows the current version."],
        ],
      },
    ],
  },
};
