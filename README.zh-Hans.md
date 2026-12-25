# YaBot

[English](README.md)

自托管的 Telegram 群管理 bot，提供基于 Cloudflare Turnstile 的入群验证，以及用于群设置和名单管理的 Mini App。

## 功能

- **入群验证**：作为入群审核 bot 处理入群申请，申请人在 Telegram 中打开验证页完成 Cloudflare Turnstile 验证，默认通过后自动批准。Telegram 未提供验证页的申请，改为私信发送验证链接。仅支持群，Telegram 不允许频道指派审核 bot。
- **按群设置**：验证时限、尝试次数、重新申请冷却时间，以及验证失败、超时或无法验证时拒绝申请还是交由管理员审核。
- **申请激增处理**：入群申请超过阈值时，按设置照常验证、交由管理员审核、拒绝或不处理。
- **Mini App**：群主查看 bot 权限和状态、修改设置并复制到其他群、查看和筛选申请记录、封禁申请人、管理黑名单和命令白名单，还可以授权有封禁权限的管理员或指定成员查看记录和处理封禁。
- **广告拦截**（可选）：检查每一条消息和发送者的名字，按设置只记录、删除，或删除并封禁。消息本身拿不准，或让人去看发送者的资料时，也会检查简介，开启 AI 复核时还会看主页上的频道。还可以在入群验证通过后先检查申请人的名字和简介，像广告的交由管理员审核或拒绝。需要自备判断服务，YaBot 不附带。
- **管理命令**：`/ban` 将用户加入本群黑名单并移出群，`/unban` 将用户移出黑名单。可限定为群主和有封禁权限的管理员，或仅群主；命令白名单中的用户不受限制。
- **维护者功能**：查看所有群，管理全局黑名单（可封禁整个群），向所有群主和状态频道发送公告，接收验证服务和判断服务的故障推送。
- **数据删除**：用户可删除自己的数据，群主可删除本群数据。
- **多语言**：界面和消息支持中文和英文。

## 快速开始

YaBot 以 Docker 镜像 `inkcrow/yabot` 发布，通过 Docker Compose 部署。部署需要域名、HTTPS 反向代理和 Cloudflare Turnstile widget。

完整步骤见[部署文档](deploy/README.zh-Hans.md)。

## 隐私

部署后，内置隐私政策位于 `https://<域名>/s/privacy`，说明保存的数据、保留期限和删除方式。

YaBot 只保存运行所需的数据：不将用户 IP 或头像写入数据库；除广告拦截记录下的消息（7 天后删除）外，不保存群消息内容。申请记录和广告记录保存对方当时的名字和用户名，并随记录一起删除；其他地方需要显示名字时向 Telegram 实时查询。

## 开发

需要 Go（版本见 `go.mod`）、Node.js 和 pnpm。

```sh
# 后端
go build ./...
go vet ./...
go test -race ./...

# Mini App
pnpm install
pnpm test
pnpm build
```

> **注意**：`pnpm build` 将 Mini App 构建到 `internal/platform/miniapp/static/dist`。该目录纳入版本控制，修改前端后须一并提交构建结果。

## 问题反馈

请在 [GitHub Issues](https://github.com/a0love/yabot/issues) 提交问题或建议。

## 许可证

[AGPL-3.0](LICENSE)
