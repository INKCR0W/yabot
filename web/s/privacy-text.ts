export const policy = {
  zh: {
    title: "YaBot 隐私政策",
    effectiveDate: "生效日期：2026-12-26",
    contact: [
      "联系方式：请通过",
      { label: "开源仓库的 issue", url: "https://github.com/a0love/yabot/issues" },
      " 反馈。",
    ],
    scope: {
      heading: "服务范围",
      body: "YaBot 是 Telegram 群管理机器人，提供入群验证、群设置和名单管理。本政策中的“群”包括 YaBot 加入的频道，“群主”包括频道创建者。YaBot 不为频道提供管理功能，也不会因频道向其创建者发送提示或公告。频道创建者将 YaBot 移出频道后，频道数据按移出群的规则删除。本政策适用于运营者通过 YaBot 机器人及其 Telegram Mini App 处理的数据。Telegram 自行处理其平台上的账号、群聊和私信数据，这些数据由 Telegram 管理。YaBot 会收到所在群聊的消息。它处理发给它的命令，并在群主启用广告拦截的群里检查每一条带文字的消息、表情包和联系人名片（见“广告拦截”），不使用也不保存其他消息内容。YaBot 也会收到群成员变化的通知（包括成员的进出和身份变化），用来发现管理员或群主的变动，以及在被标为“不是广告”的人进群或离群后，重新检查其消息（见“广告拦截”），不保存通知内容。",
    },
    verification: {
      heading: "Cloudflare Turnstile 人机验证",
      intro: [
        "Cloudflare 是为运营者提供 Turnstile 人机验证的数据处理方。验证时，浏览器中的 Turnstile 组件直接向 Cloudflare 提供 IP 地址、浏览器和设备信号（如 User-Agent 和 TLS 指纹）、网站标识和来源，以及由本次入群申请生成的校验标识。Cloudflare 也会作为数据控制方处理客户端信号，以改进其机器人检测能力。 ",
        { label: "Cloudflare 隐私政策", url: "https://www.cloudflare.com/privacypolicy/" },
        "、",
        { label: "Turnstile 补充说明", url: "https://www.cloudflare.com/turnstile-privacy-policy/" },
      ],
      details: "YaBot 从 Mini App 收到 Telegram 签名的登录数据和组件生成的验证令牌。YaBot 向 Cloudflare 的核验接口发送该令牌、服务端密钥和用于识别同一次核验请求的标识，发送的表单不包含申请人的 IP 地址。Cloudflare 返回是否通过、站点与验证动作、申请校验标识、挑战时间或错误代码。YaBot 用这些信息核对验证结果及其对应的入群申请。",
    },
    adBlocking: {
      heading: "广告拦截",
      paragraphs: [
        "运营者接入了判断服务时，群主可以启用广告拦截，默认关闭。启用后，YaBot 检查群里每一条带文字的消息、表情包和联系人名片，但不检查机器人的消息，也不检查以频道或群的身份发送的消息。对表情包，YaBot 向 Telegram 查询它所属表情包的名称，只检查这个名称；对联系人名片，只检查上面的名字，不使用也不保存电话号码。下面说的消息正文，也包括表情包的名称和名片上的名字。消息编辑后会再检查一次。某人的记录被标为“不是广告”后，YaBot 不再检查此人在本群的消息，直到其离群、重新进群，或有人在广告记录里对其选择删除消息或封禁。结果不正常，或消息可能在让人看发送者的资料时，YaBot 会先向 Telegram 查询发送者在本群的身份，管理员的消息不保存、不处理。",
        "检查时，消息正文和发送者的名字先由运营者自己服务器上的程序判断。如果这个程序对消息正文拿不准，或消息可能在让人看发送者的资料，而消息还没有被判为广告，YaBot 会向 Telegram 查询其个人简介，以及资料页上公开频道的名称、简介和最新置顶消息。名字、简介或频道有问题时，即使消息正常，也可能判为广告或拿不准。这个程序拿不准，或消息可能在让人看发送者的资料时，YaBot 把消息正文和发送者的名字发给运营者选用的第三方 AI 服务，用来判断是不是广告或成人内容，查到的简介和频道内容也一起发送。这些内容按原文发送（过长时只发送开头部分），其中的手机号、证件号等不会遮住。第三方 AI 服务如何处理收到的内容，以其自己的政策为准。群主可以关闭 AI 复核，关闭后群消息不再发给第三方，YaBot 也不再查询频道内容。为了减少发送次数，运营者自己服务器上的程序可能会在内存里记住 AI 服务给名字和简介打的分，最多 24 小时。它只保存由名字和简介算出的一串数字，不保存原文。",
        "判断结果由程序自动得出，可能有误。群主可以设置为只记录、自动删除消息，或自动删除消息并封禁发送者（加入本群黑名单并移出群）。记录的内容（包括发送者的名字、简介和频道内容）可能会用于训练判断程序（见“删除的限制”）。",
        "群主也可以让 YaBot 在入群验证通过后检查申请人，默认关闭，与上面的广告拦截分开设置。启用后，YaBot 向 Telegram 查询申请人当时的名字和个人简介，两样都检查：先由运营者自己服务器上的程序判断，拿不准时发给第三方 AI 服务。关闭上面的 AI 复核不影响这项检查。判为广告的申请按群主的设置交由管理员审核或拒绝，申请记录里注明是名字还是简介的问题。向 Telegram 查询失败时，用申请时的名字判断。简介不保存。",
      ],
    },
    retention: {
      heading: "保存的数据和期限",
      intro: "以下为默认保留安排。运营者可以调整审计、死信、退群或迁移数据、备份和日志的保留配置。数据库中按期清理的数据由后台任务分批删除。",
      categories: [
        {
          heading: "入群申请与活跃验证会话",
          body: "保存群和申请人的 Telegram ID、申请人申请时的名字和用户名、申请与更新标识、时间、验证方式、进度、尝试次数和处理状态，用于核验申请、提交结果、重启后继续处理，以及在申请记录里显示和搜索。验证时限默认 5 分钟，群主可设为 1 至 30 分钟。活跃会话保留到处理结束，包括提交审批结果所需的时间。会话关闭后移除活跃记录。",
        },
        {
          heading: "已结束的申请记录",
          body: "保存群和申请人的 ID、申请人申请时的名字和用户名、申请标识的摘要、更新 ID、时间、结果、原因（验证组件无法运行时，还包括其错误代码）、是否打开过验证页及验证方式，供群主和获授权管理本群的人（见“管理权限”）查看，并支持申请处理。群主可选 1、3、7、14 或 30 天，默认 30 天。自收到和关闭申请的时间都超过该期限后，记录进入定期清理。名字和用户名用于在申请记录里显示和搜索，随记录一起删除。没有保存名字的旧记录，名字和用户名按需向 Telegram 查询。群主或获授权的人打开某位申请人的详情时，YaBot 会向 Telegram 实时查询此人在 Telegram 上的资料（名字、用户名、简介、生日、个人频道、Star 评级、客户端语言、是否为 Premium 用户、在本群的状态，以及根据头像推断的数据中心），只展示给打开详情的人；申请人头像由其设备直接从 Telegram 加载。此外按天累计每个群的申请处理数量，不含用户身份，不随申请记录过期，随群数据清除。",
        },
        {
          heading: "广告拦截记录",
          body: "被判为广告、拿不准，或属于群主不允许的成人内容的消息会留下记录：消息正文（最多 1000 字，表情包和联系人名片则为其名称或名字）、群和发送者的 Telegram ID、发送者当时的名字和用户名、消息 ID、发送和编辑时间、判断结果、处理情况，以及最后手动处理的人的 Telegram ID，供群主和获授权管理本群的人查看。记录里还保存发送者当时的个人简介，只用于训练判断程序，不在 Mini App 里显示。AI 复核用到的频道内容也会随记录保存 7 天，只用于训练判断程序，不在 Mini App 里显示。记录保存 7 天，每个群最多 2000 条，超出时先删除最早的。判为正常的消息不保存。如果只是名字有问题，而且没有尝试删除或封禁，同一个人用同一个名字、得到同样的结果时，每个群 24 小时内只记一条。消息编辑后又被判出问题的，编辑后的内容另留一条记录。简介在检查或留下记录时向 Telegram 查询，查不到就留空。打开某条记录时，YaBot 会像申请人详情一样向 Telegram 实时查询发送者的资料，以及处理人的名字，不保存。为了知道谁不用再检查，YaBot 保存被标为“不是广告”的人的 Telegram ID 和所在的群，在其离群、重新进群、有人在广告记录里对其选择删除消息或封禁、删除个人数据、群数据被清除，或运营者停用判断服务时删除。如果标记时此人已经不在群里（例如已被封禁移出），会保留到上述其他情况发生。",
        },
        {
          heading: "私信验证",
          body: "申请进入私信验证时，YaBot 会尝试通过 Telegram 私信发送仅适用于本次申请的验证链接。链接绑定申请人的 Telegram 账号和验证会话。链接票据本身不写入 YaBot 数据库。发私信用的私聊 ID 随活跃会话删除，不进入已结束的申请记录。群里查看记录的人会看到“私信验证”标注。申请人在冷却期内再次申请时，YaBot 也会尝试私信告知多久后可以重新申请，每次冷却最多一次。已发送的私信保留在 Telegram，YaBot 不会编辑或删除它。",
        },
        {
          heading: "群信息",
          body: "保存群 ID、群名、群类型、机器人在群里的权限与审核指派状态、群生命周期信息和群主的 Telegram 用户 ID，以显示和管理群、核对权限及处理退群或迁移。YaBot 也使用群主 ID 向群主私信与本群有关的提示及运营者公告。群主身份是 Telegram 返回的创建者（creator）身份的镜像，也包括匿名群主。群信息在服务该群期间保存，退群或迁移后按下述规则清理。",
        },
        {
          heading: "群设置与设置审计",
          body: "群设置保存设置值、更新者 ID（有记录时）和更新时间，供机器人按群运行。设置保留到修改或随群数据清除。设置修改记录保存变更内容、时间和操作者 ID（有记录时），用于查阅设置变更，默认保留 90 天，每个群最多保留最近 500 条。",
        },
        {
          heading: "管理权限",
          body: "默认只有群主可以在 Mini App 里管理群。群主可以授权有封禁权限的管理员，或把个别群成员加入管理白名单。获授权的人可以查看申请记录、广告记录、申请人详情和黑名单，处理广告记录（包括删除消息），封禁用户，以及修改黑名单，不能修改设置或删除本群数据。此人每次查看记录、封禁或修改名单时，YaBot 都会向 Telegram 核对其当前的身份。首页列出的群名和运行状态不经此核对。群主授权管理员期间，YaBot 保存有封禁权限的管理员的 Telegram 用户 ID 和记录时间，用于列出其可以管理的群。名单在管理员变动时，以及 YaBot 定期向 Telegram 核对时更新。群主取消授权后，名单立即失效，并在下一次核对时删除。",
        },
        {
          heading: "黑名单、命令白名单与管理白名单",
          body: "群名单属于群配置，用户条目只存 Telegram 用户 ID 和添加时间，用于拦截被列入黑名单的申请，或核对命令权限和管理权限。条目保留到被移除或该群数据被清除。运营者管理的全局黑名单也可以包含被封禁的群 ID，全局条目保留到被移除。",
        },
        { heading: "个人语言偏好", body: "主动选择中文或 English 时，保存 Telegram 用户 ID 和所选语言，以便使用该语言显示界面及发送适用的消息。选择“跟随 Telegram”或删除个人数据时清除偏好。" },
        {
          heading: "维护者账号",
          body: "运营者指定的维护者账号，其 Telegram 用户 ID 保存在实例配置中，用于授权维护功能，以及发送故障和更新通知，保留到运营者从配置中移除。维护者设置的状态频道 ID 保存在维护设置中，用于故障通知和公告，直到维护者更换或清空。",
        },
        { heading: "死信", body: "Telegram 更新无法处理时，保存更新 ID、更新类型、简短错误摘要和记录时间，用于排查故障。死信不包含原始更新正文，默认保留 30 天。" },
        { heading: "退群或迁移后的群数据", body: "YaBot 退群或群迁移后，旧群的数据默认保留 30 天，再由后台清理。清理要求 YaBot 一直处于已退群状态。YaBot 因群一直未启用、长期闲置而主动退出时，数据会更早清除。" },
        {
          heading: "备份",
          body: "数据库快照（每日快照及升级改库前的快照）用于灾难恢复或版本升级回滚。本地默认轮换保留最近 7 份每日快照，正常运行时约为 7 天。升级改库前的快照默认也保留约 7 天。服务停运或连续备份失败时，本地旧快照可能保留更久。异机备份如有启用，由运营者配置清理，部署手册规定按 7 天保留。",
        },
        {
          heading: "服务日志",
          body: "用于诊断和运行维护，可能包含 Telegram 用户 ID、群 ID、频道 ID、私聊 ID，以及相关操作和结果，例如入群申请的处理结果与原因、设置页的访问与权限判定、请求失败的原因。保留期由运营者在宿主机上设置，部署手册建议 30 天。",
        },
      ],
      details: "除申请人当时的名字和用户名，以及广告拦截记录中发送者当时的名字、用户名、个人简介和频道内容，以及联系人名片上的名字随记录保存外，YaBot 不把原始 Telegram 登录数据、Turnstile 验证令牌、用户 IP 地址、个人简介、头像、用户名字、Telegram 用户名或把机器人加入群的人的身份写入业务数据库。名单、没有保存名字的旧申请记录或申请人详情需要显示名字或资料时，YaBot 按需向 Telegram 查询，服务端不缓存查到的资料。名字、用户名和个人简介不写入日志。把机器人加入群的人的 Telegram 语言代码只用于选择当次引导消息的语言。YaBot 的 HTTP 服务访问日志不记录客户端 IP，YaBot 会在内存中用 IP 限制请求频率。",
    },
    deletion: {
      heading: "删除数据",
      items: [
        [
          { strong: "删除个人数据。" },
          " 在 Telegram 打开与 YaBot 的私聊，点击 ",
          { strong: "Settings" },
          "，进入“我的数据”，选择“删除我的数据”并确认。YaBot 删除你已有的入群验证会话、申请记录、广告拦截记录、广告拦截的免检标记和个人语言偏好，匿名化设置审计中的操作者身份，清除广告拦截记录中的处理人 ID，清空群设置中的更新者 ID 和群信息中的群主 ID，并把你从保存的管理员名单中移除。验证会取消，尚未提交审批决定的申请留给群管理员处理。已提交的决定仍可能由 Telegram 执行。若你提交的群删除请求仍在等待 YaBot 退群，该请求也会撤销。新的入群申请可以产生新的记录。删除后，你在启用了广告拦截的群里的消息照常检查，之前被标为“不是广告”也一样。个人删除不影响黑名单、命令白名单、管理白名单或实例配置中的维护者 ID。",
        ],
        [
          { strong: "重新记录群主身份。" },
          " 只要你仍是 YaBot 所在群的群主，YaBot 在删除后向 Telegram 重新核对或确认你的群主身份时，会再次保存你的群主 ID。如果你仍是有封禁权限的管理员，且群主授权了管理员，下一次核对也会再次保存你的管理员 ID。",
        ],
        [
          { strong: "删除群数据。" },
          " 群主在 Telegram 打开与 YaBot 的私聊，点击 ",
          { strong: "Settings" },
          "，进入对应的群页面，选择“删除本群数据”，并在确认框中确认。受理后 YaBot 会退出该群，后台在 YaBot 保持退群状态时清理该群的记录、设置和群名单等数据。若删除请求受理后仍有效，群主直接把 YaBot 移出群也会触发清理，后台会在确认退群后尽快清除数据。若 YaBot 仍在群里，且发现群主已变更或自身的管理员身份被撤销，请求会失效，数据按正常使用保留。如果清理完成前重新把 YaBot 拉入该群，清理会中止，已清除的数据不会恢复，剩余数据按正常使用保留。YaBot 在群里已不是管理员时，群页面的删除入口不可用。群主可以在 Telegram 中直接移除 YaBot，数据按退群后的保留期清理。此操作的范围是该群在 YaBot 的数据。全局黑名单由运营者管理，平台数据由 Telegram 管理。",
        ],
      ],
    },
    limits: {
      heading: "删除的限制",
      items: [
        "删除个人或群数据不影响服务日志。日志按运营者配置的保留期清理。",
        "运营者可能会从广告拦截记录中另外保存消息和发送者的名字、用户名、个人简介与频道内容，用于训练判断程序。这些副本不受 7 天期限限制，删除个人或群数据时不会一并删除。",
        "灾难恢复或版本升级回滚时，从快照恢复数据库会带回快照之后已删除的数据。YaBot 无法自动重做快照之后发生的删除。恢复时被替换下来的旧数据库由运营者核对恢复结果后删除。",
        "若你在快照之后删除过个人数据，恢复后需要重新删除。若恢复带回了已删除的群数据且 YaBot 已不在该群，YaBot 核实退群状态后，该群将从管理入口移除。后台通常按退群后的保留期（默认 30 天）清理该群的数据。",
        "断电可能使最后提交的删除回滚。",
        "删除后，旧内容可能仍留在服务器数据库文件的空闲空间里，直到被新数据覆盖。YaBot 不再读取这些内容，之后生成的快照也不包含它们。",
      ],
    },
  },
  en: {
    title: "YaBot Privacy Policy",
    effectiveDate: "Effective date: 2026-12-26",
    contact: [
      "Contact us by opening an ",
      { label: "issue in the open-source repository", url: "https://github.com/a0love/yabot/issues" },
      ".",
    ],
    scope: {
      heading: "Scope",
      body: "YaBot manages Telegram groups, verifies join requests, and provides group settings and list management. In this policy, “group” includes channels that YaBot has joined, and “group owner” includes channel creators. YaBot provides no management features for channels and sends their creators no notices or announcements about them. After a channel creator removes YaBot, the channel's data is deleted under the same rules as for a group. This policy covers data the operator processes through the YaBot bot and its Telegram Mini App. Telegram handles its own platform data, including accounts, group chats, and private messages. YaBot receives group chat messages. It processes commands addressed to it and, in groups whose owner has turned on ad blocking, checks every message with text, sticker, and shared contact (see “Ad blocking”). It neither uses nor stores the contents of other messages. YaBot also receives notices of membership changes, such as people joining, leaving, or changing role. It uses them to detect changes of admins or the owner, and, once someone marked “Not an ad” joins or leaves, to check their messages again (see “Ad blocking”). It does not store the notices.",
    },
    verification: {
      heading: "Cloudflare Turnstile verification",
      intro: [
        "Cloudflare acts as the operator’s data processor when it provides Turnstile verification. During verification, the Turnstile widget in your browser sends Cloudflare your IP address, browser and device signals such as the User-Agent and TLS fingerprint, the site key and origin, and a verification identifier derived from your join request. Cloudflare also acts as a data controller when it processes client-side signals to improve its bot detection. ",
        { label: "Cloudflare Privacy Policy", url: "https://www.cloudflare.com/privacypolicy/" },
        ", ",
        { label: "Turnstile Addendum", url: "https://www.cloudflare.com/turnstile-privacy-policy/" },
      ],
      details: "YaBot receives Telegram-signed login data and the token generated by the widget from the Mini App. YaBot sends the token, its server-side secret, and an identifier for the verification request to Cloudflare’s verification endpoint. The form omits the applicant’s IP address. Cloudflare returns the verification outcome, hostname and action, the join request verification identifier, the challenge timestamp or error codes. YaBot uses this information to check the outcome and confirm that it belongs to the join request.",
    },
    adBlocking: {
      heading: "Ad blocking",
      paragraphs: [
        "If the operator has connected a classifier service, group owners can turn on ad blocking. It is off by default. When it is on, YaBot checks every message with text, sticker, and shared contact in the group, except messages from bots and messages sent as a channel or as the group. For a sticker, YaBot asks Telegram for the name of the pack it belongs to and checks only that name. For a shared contact, it checks only the name and neither uses nor stores the phone number. Below, the message text also means the name of a sticker pack or of a shared contact. A message is checked again after it is edited. Once someone’s record is marked “Not an ad”, YaBot no longer checks that person’s messages in that group until they leave, join again, or someone chooses to delete their message or ban them in the ad records. If the result is not normal, or the message may be sending its readers to the sender’s profile, YaBot first asks Telegram for the sender’s role in the group. Messages from admins are neither stored nor acted on.",
        "The message text and the sender’s name are first judged by a program on the operator’s own server. If that program is unsure about the message text, or if the message may be sending its readers to the sender’s profile, and the message has not been judged an ad yet, YaBot looks up the bio from Telegram, along with the name, description, and newest pinned message of the public channel shown on the profile. A problem in the name, bio, or channel can make a normal message count as an ad or as unsure. If that program is unsure, or if the message may be sending its readers to the sender’s profile, YaBot sends the message text and the sender’s name to a third-party AI service chosen by the operator, to decide whether they contain an ad or adult content. The bio and channel content that were looked up are sent too. These texts are sent as written, with only the beginning of long texts, and phone numbers, ID numbers and the like are not masked. How the AI service handles what it receives is governed by its own policy. Group owners can turn AI reviews off; group messages are then no longer sent to the third party, and YaBot no longer looks up channel content. To send less, the program on the operator’s own server may remember in memory how the AI service scored a name or bio, for up to 24 hours. It keeps only a number computed from the name or bio, not the text itself.",
        "The results are produced automatically and can be wrong. The owner can choose to only record the message, to delete it automatically, or to delete it and ban the sender automatically, which adds them to the group’s blacklist and removes them from the group. What is recorded, including the sender’s name, bio, and channel content, may be used to train the program (see “Limits on deletion”).",
        "Group owners can also have YaBot check applicants once they pass join verification. This is off by default and set separately from the ad blocking above. When it is on, YaBot looks up the applicant’s current name and bio from Telegram and checks both: first with the program on the operator’s own server, then with the third-party AI service if that program is unsure. Turning off AI reviews above does not affect this check. If they are judged to be an ad, the request is left to the group’s admins or declined, as set by the owner, and the join request record says whether it was the name or the bio. If the lookup fails, YaBot uses the name from the join request. YaBot does not store the bio.",
      ],
    },
    retention: {
      heading: "Data we keep and for how long",
      intro: "The periods below are defaults. The operator can configure the retention of settings audits, dead letters, data for groups the bot left or that migrated, backups, and logs. A background task removes expired database records in batches.",
      categories: [
        {
          heading: "Join requests and active verification sessions",
          body: "We store the group and applicant’s Telegram IDs, the applicant’s name and username at the time of the request, request and update identifiers, timestamps, verification method, progress, attempt count, and processing status. This lets YaBot verify the request, submit the outcome, resume work after a restart, and show and search the request in the join request list. The verification window defaults to 5 minutes, and the group owner can set it to 1–30 minutes. An active session is kept until processing ends, including time needed to submit the decision. The active record is removed when the session closes.",
        },
        {
          heading: "Completed application records",
          body: "We store the group and applicant IDs, the applicant’s name and username at the time of the request, a hash of the request identifier, the update ID, timestamps, outcome, reason (including the error code if the verification component could not run), whether the verification page was opened, and verification method. This supports request processing and lets the group owner and people authorized to manage the group (see “Access”) review applications. The owner can choose 1, 3, 7, 14, or 30 days, with 30 days as the default. A record becomes eligible for routine cleanup once both its receipt and closure timestamps are older than that period. Names and usernames are used to show and search the records and are deleted with them. For older records without a saved name, they are looked up from Telegram as needed. When the group owner or an authorized person opens an applicant’s details, YaBot looks up that person’s Telegram profile details (name, usernames, bio, birthday, personal channel, Star rating, client language, Premium status, standing in the group, and the data center inferred from the profile photo) and shows them only to the person who opened them. The applicant’s profile photo is loaded by that person’s device directly from Telegram. YaBot also keeps daily counts of how join requests ended in each group. These counts contain no user identity and do not expire with the records. They are cleared with the group’s data.",
        },
        {
          heading: "Ad blocking records",
          body: "A message judged to be an ad, one the check is unsure about, or adult content that the owner does not allow leaves a record: the message text (up to 1,000 characters; for a sticker or a shared contact, the name of the pack or the contact), the group and sender’s Telegram IDs, the sender’s name and username at the time, the message ID, the times it was sent and edited, the result, what was done about it, and the Telegram ID of the last person who acted on it by hand. The group owner and people authorized to manage the group can view the records. The record also keeps the sender’s bio at the time. It is used only to train the classifier program and is not shown in the Mini App. Channel content that an AI review took into account is also kept with the record for 7 days, used only to train the classifier program, and not shown in the Mini App. Records are kept for 7 days, with at most 2,000 per group; beyond that, the oldest are deleted first. Messages judged normal are not stored. When only the name was the problem and no deletion or ban was attempted, the same name of the same person with the same result is recorded once per group within 24 hours. If a problem is found after a message is edited, the edited version leaves its own record. The bio is looked up from Telegram during the check or when the record is made, and left empty if that fails. When someone opens a record, YaBot looks up the sender’s profile, as it does for applicant details, and the name of the person who acted on it from Telegram. It does not store them. To know who no longer needs checking, YaBot stores the Telegram IDs of people marked “Not an ad” and the group they were marked in. This is deleted when they leave or join again, when someone chooses to delete their message or ban them in the ad records, when they delete their personal data, when the group’s data is cleared, or when the operator turns the classifier service off. If they had already left the group when marked, for example after a ban, it stays until one of the other cases happens.",
        },
        {
          heading: "Private chat verification",
          body: "When a join request proceeds to verification by private message, YaBot attempts to send a verification link that applies only to that request. The link is tied to the applicant’s Telegram account and verification session. YaBot does not store the link ticket itself in its database. The private chat ID used to send the message is removed with the active session and is excluded from the completed application record. People who can review the group’s records see it marked “Private chat.” If an applicant requests again during a cooldown, YaBot also attempts to send them a message saying how long to wait, at most once per cooldown. Sent messages remain on Telegram, and YaBot does not edit or delete them.",
        },
        {
          heading: "Group information",
          body: "We store the group ID, title and type, the bot’s permissions and verification assignment, group lifecycle information, and the owner’s Telegram user ID. YaBot uses them to display and manage the group, check permissions, and handle removal or migration. YaBot also uses the owner’s ID to send private messages about the group and announcements from the operator. YaBot mirrors the creator identity reported by Telegram, including for anonymous owners. Group information is kept while the group uses the service and cleaned up after the bot leaves or the group migrates as described below.",
        },
        {
          heading: "Group settings and settings audits",
          body: "Group settings record the selected values, the ID of the person who last updated them when available, and the update time so YaBot can apply each group’s choices. Settings are kept until changed or cleared with the group’s data. The settings audit records the changes, the time, and the actor’s ID when available so changes can be reviewed. Audit entries are kept for 90 days by default. The audit log is limited to the 500 most recent entries per group.",
        },
        {
          heading: "Access",
          body: "By default, only the group owner can manage a group in the Mini App. The owner can also authorize admins with permission to ban, or add individual group members to the access allowlist. Authorized people can view join request records, ad records, applicant details, and the blacklist, act on ad records (including deleting messages), ban users, and edit the blacklist. They can’t change settings or delete the group’s data. YaBot checks the person’s current status with Telegram every time they view records, ban someone, or edit the list. The group names and statuses listed on the home page are not part of this check. While the owner authorizes admins, YaBot stores the Telegram user IDs of admins with permission to ban and the time they were recorded, so it can list the groups they can manage. The list is updated when admins change and when YaBot periodically checks the group with Telegram. If the owner withdraws the authorization, the list stops having any effect at once and is deleted at the next check.",
        },
        {
          heading: "Blacklists, command allowlists, and access allowlists",
          body: "Group lists are part of group configuration. User entries contain only a Telegram user ID and the time it was added. YaBot uses them to block listed applicants or check permission to use commands or manage the group. Entries are kept until removed or the group’s data is cleared. The operator’s global blacklist can also hold banned group IDs. Global entries are kept until removed.",
        },
        {
          heading: "Personal language preference",
          body: "If you choose Chinese or English, YaBot stores your Telegram user ID and chosen language to display the interface and send applicable messages in that language. The preference is cleared when you select “Follow Telegram” or delete your personal data.",
        },
        {
          heading: "Maintainer accounts",
          body: "The operator stores the Telegram user IDs of designated maintainers in the instance configuration to authorize access to maintenance features and send outage and update notifications. The IDs stay in the configuration until the operator removes them. YaBot stores the status channel ID in maintenance settings for outage notifications and announcements until a maintainer changes or clears it.",
        },
        {
          heading: "Dead letters",
          body: "If a Telegram update cannot be processed, YaBot stores the update ID, update type, a short error summary, and the time it was recorded for troubleshooting. The original update payload is excluded. The default retention is 30 days.",
        },
        {
          heading: "Data for groups the bot left or that migrated",
          body: "After YaBot leaves a group or a group migrates, the old group’s data is kept for 30 days by default and then cleared by a background task. Cleanup requires YaBot to remain out of the group. If YaBot leaves because the group was never activated and remained idle, its data is cleared sooner.",
        },
        {
          heading: "Backups",
          body: "Database snapshots, taken daily and before upgrades that change the database, are used for disaster recovery or version rollback. By default, the latest 7 local daily snapshots are kept, covering about 7 days during normal operation. Pre-upgrade snapshots are also kept for about 7 days by default. Older local snapshots may remain longer if the service is stopped or backups repeatedly fail. If off-site backups are enabled, the operator configures their cleanup under the deployment guide’s 7-day retention period.",
        },
        {
          heading: "Service logs",
          body: "Logs help diagnose problems and run the service. They may contain Telegram user IDs, group IDs, channel IDs, private chat IDs, and related actions and outcomes, such as join request outcomes and reasons, settings page access and authorization decisions, and reasons for request failures. The operator configures retention on the host. The deployment guide recommends 30 days.",
        },
      ],
      details: "Apart from the names and usernames of applicants and the names, usernames, bios, and channel content of senders and the names of shared contacts in ad blocking records, which are saved with those records, YaBot does not write raw Telegram login data, Turnstile tokens, user IP addresses, bios, profile photos, display names, Telegram usernames, or the identity of the person who added the bot to a group to its database. When a list, an older application record without a saved name or an applicant’s details need a name or profile, YaBot looks it up from Telegram as needed and does not cache the result on the server. Names, usernames, and bios are not written to logs. YaBot uses the Telegram language code of the person who added the bot only to choose the language of that onboarding message. YaBot’s HTTP access logs omit client IP addresses. YaBot uses IP addresses in memory to rate-limit requests.",
    },
    deletion: {
      heading: "Deleting data",
      items: [
        [
          { strong: "Delete your personal data." },
          " Open a private chat with YaBot in Telegram and tap ",
          { strong: "Settings" },
          ". Open “My data,” select “Delete my data,” and confirm. YaBot deletes your existing verification sessions, application records, ad blocking records, exemptions from ad blocking, and personal language preference, anonymizes your identity in settings audit entries, clears your ID as the person who acted on ad blocking records, clears your updater ID from group settings and your owner ID from group information, and removes you from stored lists of admins. YaBot cancels verification and leaves join requests for group administrators to handle if no decision has been submitted. Telegram may still act on decisions already submitted. If YaBot has yet to leave a group in response to a deletion request you submitted, personal deletion also cancels that request. New applications can create new records. After deletion, your messages in groups that use ad blocking are checked as usual, even if you had been marked “Not an ad”. Personal deletion leaves blacklists, command allowlists, access allowlists, and maintainer IDs in the instance configuration in place.",
        ],
        [
          { strong: "When your owner identity is saved again." },
          " If you still own a group that YaBot is in, YaBot will store your owner ID again when it next checks or confirms your owner status with Telegram after deletion. If you are still an admin with permission to ban in a group whose owner authorizes admins, the next check will also store your admin ID again.",
        ],
        [
          { strong: "Delete group data." },
          " If you own the group, open a private chat with YaBot in Telegram and tap ",
          { strong: "Settings" },
          ". Open the group’s page, select “Delete group data,” and confirm in the dialog. Once the request is accepted, YaBot leaves the group. A background task clears the group’s records, settings, lists, and other data while YaBot remains out of the group. If the group owner removes YaBot directly while an accepted request is still valid, the request stays valid and the background task clears the data as soon as possible once YaBot detects the removal. If YaBot detects a change of group owner or loss of its administrator status while it is still in the group, the request becomes invalid and the data is retained under normal use. Adding YaBot back before cleanup finishes stops the cleanup. Data already cleared stays deleted, and any remaining data is retained under normal use. If YaBot is still in the group but no longer an administrator, the delete option on the group page is unavailable. The group owner can remove YaBot directly in Telegram, and the data is cleaned up after the usual retention period for groups YaBot has left. This action covers the group’s data in YaBot. The operator manages the global blacklist, and Telegram manages its platform data.",
        ],
      ],
    },
    limits: {
      heading: "Limits on deletion",
      items: [
        "Deleting personal or group data does not clear service logs. Logs expire under the operator’s retention settings.",
        "The operator may save copies of messages from ad blocking records, with the sender’s name, username, bio, and channel content, to train the classifier program. The 7-day limit does not apply to these copies, and deleting personal or group data does not delete them.",
        "Restoring the database from a snapshot for disaster recovery or rollback after a version upgrade brings back data deleted after the snapshot was taken. YaBot cannot automatically repeat deletions made after that snapshot. The operator deletes the old database after verifying the restore.",
        "If you deleted personal data after the snapshot was taken, you need to delete it again after the restore. If the restore brings back deleted group data and YaBot is already out of the group, the group is removed from the management interface once YaBot confirms it is out. A background task normally clears the group’s data under the retention period for groups YaBot has left, which defaults to 30 days.",
        "A power outage can roll back the most recently committed deletion.",
        "Deleted data may remain in unused space in the database file on the server until new data overwrites it. YaBot no longer reads this data, and subsequent snapshots do not include it.",
      ],
    },
  },
};
