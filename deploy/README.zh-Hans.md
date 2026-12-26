# 部署 YaBot

[English](README.md)

YaBot 通过 Docker Compose 部署，镜像为 `inkcrow/yabot`。一个目录对应一个实例，配置、密钥、数据库和备份均存放在该目录下。本文以 `/opt/yabot` 为例，请将 `yabot.example.com` 替换为实际域名。

## 前提条件

- Linux 服务器，已安装 Docker 和 Compose 插件（`docker compose version` 可输出版本），入站开放 TCP 80 和 443。
- 解析到该服务器的域名，以及同机运行、支持 HTTPS 反向代理的 Web 服务器（Nginx、1Panel、宝塔均可）。
- 在 BotFather 创建的 bot 及其 token。
- Cloudflare 账号，用于创建 Turnstile widget。
- 异机备份位置，例如另一台机器的 SFTP，或未开启版本控制的 S3 兼容存储。

> **警告**：同一个 bot token 只能运行一个实例，测试环境也不例外。两个实例使用同一 token 时，Telegram 返回 409，两个实例会反复互相挤掉。迁移服务器时，先在旧服务器执行 `docker compose down`，再在新服务器启动。

## 安装

### 1. 配置 BotFather

1. 开启 Guard Mode、Allow Groups 和 Group Privacy。
2. 将 Main Mini App URL 设为 `https://yabot.example.com/s/`。
3. 将隐私政策链接设为 `https://yabot.example.com/s/privacy`（YaBot 内置的完整隐私政策）。
4. 将默认管理员权限设为 `invite_users` 和 `restrict_members`；如需接入判断服务使用[广告拦截](#广告拦截)，再加上 `delete_messages`（YaBot 每次启动时也会自动设置）。
5. 保持 Inline、Secretary、Bot-to-Bot、Threaded、Guest 和 Bot Management 关闭。
6. 清除该 token 以前设置过的命令菜单。

`telegram.commands = true`（默认）时，YaBot 自行维护私聊的 `/start` 菜单和群管理员的 `/ban`、`/unban` 菜单。其他作用域或语言下的旧菜单需要手动删除。以下脚本会提示输入 token（不回显）；每份旧菜单写一行，按示例填写作用域、群 ID 和语言，成功时输出 `"ok":true`。

```bash
(
  set -e
  read -rsp 'Bot token: ' BOT_TOKEN
  printf '\n'
  delete_commands() {
    printf 'url = "https://api.telegram.org/bot%s/deleteMyCommands"\n' "$BOT_TOKEN" |
      curl -sS --config - --data-urlencode "scope=$1" --data-urlencode "language_code=$2"
    printf '\n'
  }
  delete_commands '{"type":"default"}' ''
  delete_commands '{"type":"chat_administrators","chat_id":-1001234567890}' 'zh'
  delete_commands '{"type":"chat_member","chat_id":-1001234567890,"user_id":123456789}' ''
)
```

### 2. 创建 Turnstile widget

在 Cloudflare 创建一个正式的 Turnstile widget，hostname 填写你的域名（与 `http.public_base_url` 的域名相同），并记下 site key 和 secret。

> **注意**：Cloudflare 的公开测试 key 无法通过后端校验，必须使用正式 widget。

### 3. 下载文件

以 root 身份（`sudo -i`）执行以下命令。脚本会安装最新的正式版，并把镜像固定到该版本。

```sh
(
  set -e
  test ! -e /opt/yabot/.env
  install -d -m 0750 /opt/yabot
  cd /opt/yabot
  version=$(curl -fsSL -o /dev/null -w '%{url_effective}' https://github.com/a0love/yabot/releases/latest)
  version=${version##*/v}   # 要安装指定版本，把这两行换成 version=1.2.3
  printf '%s\n' "$version" | grep -Eqx '[0-9]+\.[0-9]+\.[0-9]+' || { echo 'No release found' >&2; exit 1; }
  base="https://raw.githubusercontent.com/a0love/yabot/v$version/deploy"
  install -d -o 65532 -g 65532 -m 0700 data
  curl -fsSL "$base/docker-compose.yml" -o docker-compose.yml
  sed -i "s|^\( *image: inkcrow/yabot:\).*|\1$version|" docker-compose.yml
  grep -q "image: inkcrow/yabot:$version\$" docker-compose.yml
  curl -fsSL "$base/config.example.toml" -o config.toml
  chmod 0644 config.toml
  env=$(curl -fsSL "$base/env.example")
  (umask 077; printf '%s\n' "$env" > .env)
  openssl rand -base64 32
)
cd /opt/yabot
```

脚本在任一步失败时停止；`.env` 已存在时不做任何操作。`data/` 的属主为 65532，即镜像内运行 YaBot 的非 root 用户。

> **注意**：配置文件与镜像必须来自同一版本。YaBot 遇到无法识别的配置项会拒绝启动。

### 4. 填写配置

在 `.env` 中填写：

| 变量 | 说明 |
| --- | --- |
| `YABOT_TELEGRAM_TOKEN` | bot token |
| `YABOT_TURNSTILE_SECRET` | Turnstile secret |
| `YABOT_HMAC_KEY` | 上一步 `openssl` 输出的字符串。请另行保存一份，迁移和恢复时需要 |
| `TZ`（可选） | 日志时区，例如 `Asia/Shanghai`。不设置时跟随宿主机 |

在 `config.toml` 中填写：

| 配置项 | 说明 |
| --- | --- |
| `http.public_base_url` | `https://yabot.example.com` |
| `turnstile.site_key` | Turnstile site key |
| `maintainer.user_ids` | 维护者的 Telegram 用户 ID |
| `stats.timezone` | 验证统计按此 IANA 时区划分日期，例如 `Asia/Singapore`。默认为 `UTC`，修改只影响之后的计数。 |

其余配置项保持默认即可，说明见文件内注释。

> **注意**：维护者需要先私聊 bot 发送一次 `/start`，否则收不到故障推送和新版本通知。如需使用状态频道，先将 bot 设为频道管理员（发送消息和邀请用户权限），再在 Mini App 的「故障推送」中填写频道。

### 5. 配置反向代理

YaBot 只监听 `127.0.0.1:8080`，由 Web 服务器对外提供 HTTPS。反向代理需要满足：

- 与 YaBot 在同一台机器上，转发到 `http://127.0.0.1:8080`（YaBot 只信任来自 127.0.0.1 的代理头）。
- 显式设置 `X-Forwarded-For $proxy_add_x_forwarded_for`（否则客户端可伪造 IP，按 IP 限流失效）。
- 对外使用 HTTPS（Telegram 只通过 https 打开 Mini App）。
- 访问日志不记录 `$request` 和 `$http_referer`（私信验证链接带有 `?t=` 票据）。最简单的做法是 `access_log off;`。
- 不启用 gzip，不修改 `Content-Security-Policy`（由 YaBot 自行处理）。

Nginx 示例：

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    access_log off;   # 请求行可能带有 ?t= 票据
}
```

使用 1Panel 或宝塔时，创建反向代理站点，目标地址填写 `http://127.0.0.1:8080`，申请证书并开启 HTTPS，然后检查生成的配置中包含 `X-Forwarded-For` 且已关闭访问日志。

> **注意**：面板的 Nginx 如果运行在未使用宿主机网络的容器中，其 127.0.0.1 指向容器本身，访问会一直返回 502。

#### Cloudflare 代理（橙云）

推荐使用灰云（DNS only）。开启橙云时，必须在 server 块中配置真实 IP，否则 YaBot 看到的客户端 IP 均为 Cloudflare 节点，按 IP 限流会把大量用户计入同一个桶。IP 段以 <https://www.cloudflare.com/ips/> 为准，IPv4 和 IPv6 都需要添加，列表变化时同步更新。

```nginx
set_real_ip_from 173.245.48.0/20;   # 每个 Cloudflare IP 段一行
set_real_ip_from 2400:cb00::/32;
real_ip_header CF-Connecting-IP;
# location 中改为：proxy_set_header X-Forwarded-For $remote_addr;
```

### 6. 启动并验证

在 `/opt/yabot` 中执行：

```sh
docker compose up -d
curl -i http://127.0.0.1:9090/healthz
```

`/healthz` 应返回 200 和 `"healthy":true`。也可以在 1Panel 中通过「容器 → 编排 → 创建编排 → 路径选择」导入 `/opt/yabot/docker-compose.yml`。

> **注意**：同一实例只使用一种方式管理。命令行和 1Panel 各启动一个容器时，后启动的容器无法获取数据目录锁，会持续重启。

启动后：

1. 访问 `https://yabot.example.com/s/`，确认页面可以打开且证书有效。
2. 将 bot 加入测试群并设为管理员，在群设置中将其指派为入群审核 bot。
3. 使用另一个账号申请入群并完成验证。申请被批准即表示安装成功。

### 7. 设置日志保留期

容器日志写入 journald，其中包含 `user_id` 和 `chat_id`。日志最多保留 30 天，请在宿主机上设置（对整台机器生效）：

```sh
install -d /etc/systemd/journald.conf.d
printf '[Journal]\nMaxRetentionSec=30day\nMaxFileSec=1day\n' > /etc/systemd/journald.conf.d/retention.conf
systemctl restart systemd-journald
```

> **注意**：安装了 rsyslog 的系统（例如 Ubuntu）还会将日志写入 `/var/log/syslog`，其 logrotate 周期同样不得超过 30 天。

### 8. 配置异机备份

YaBot 每天使用 `VACUUM INTO` 在 `data/backup/` 生成一份快照，日志中记为 `store backup published`，本地保留 `store.backup_keep` 份（默认 7）。

> **警告**：异机同步必须配置。远端同样只能保留 7 天，避免用户已删除的数据长期留在备份里。只同步快照，不要同步正在使用的 `data/yabot.db` 及其 `-wal`、`-shm` 文件。

远端需要保留文件修改时间，且删除后不进入回收站。Google Drive 需要给 `rclone delete` 加 `--drive-use-trash=false`；SFTP 需要在配置时设置 `known_hosts_file`。

1. 以 root 身份执行 `rclone config` 配置远端。
2. 创建同步脚本并手动运行一次，确认远端收到文件。将 `backup-remote:yabot` 替换为实际的远端和路径（S3 写作 `远端:桶名/前缀`）。

   ```sh
   cat > /usr/local/sbin/yabot-offsite-backup <<'EOF'
   #!/bin/sh
   rclone copy /opt/yabot/data/backup backup-remote:yabot --include 'yabot-*.db' --max-age 6d
   copied=$?
   rclone delete backup-remote:yabot --include 'yabot-*.db' --min-age 6d || exit 1
   exit $copied
   EOF
   chmod 0755 /usr/local/sbin/yabot-offsite-backup
   /usr/local/sbin/yabot-offsite-backup
   ```

3. 执行 `crontab -e`，添加每日任务：`0 4 * * * /usr/local/sbin/yabot-offsite-backup`。cron 的 PATH 通常只有 `/usr/bin:/bin`，rclone 不在其中时，在脚本中使用完整路径（`command -v rclone` 可查）。
4. 定期核对远端最新和最旧快照的日期（cron 失败时不会有通知）。
5. 上线前按[恢复](#恢复)一节进行一次演练。

### 广告拦截

可选。YaBot 本身不判断消息，而是询问你在同一台服务器上运行的判断服务。YaBot 不附带判断服务和模型。没有接入时，Mini App 不显示任何广告拦截的内容。

在 `config.toml` 的 `[ads]` 中填写 `service_url`，例如 `http://127.0.0.1:8090`（本机环回地址的 HTTP，不带路径），然后执行 `docker compose up -d --force-recreate`。再打开维护者页面的「广告判断」，查看服务是否正常，并输入消息试用。广告拦截默认关闭，由群主在各自的群里启用。群主还可以让 YaBot 在入群验证通过后检查申请人的名字和简介：在「入群验证」的「名字或简介像广告时」里选择处理方式。需要删除广告的群，bot 要有删除消息的权限。

判断服务需要响应以下三个请求，返回状态码 200 和 JSON：

| 请求 | 内容 | 返回 |
| --- | --- | --- |
| `GET /healthz` | 无 | `{"model":"v1","review":true}`，须在 3 秒内返回：模型版本，以及是否配置了用于复核的 AI 服务 |
| `POST /v1/check` | `{"text":"…","name":"…","bio":"…","channel":"…"}` | 判断结果，须在 5 秒内返回 |
| `POST /v1/review` | `{"text":"…","name":"…","bio":"…","channel":"…"}` | 参考 AI 服务意见后的判断结果，须在 25 秒内返回。没有配置 AI 服务时，用其他状态码返回 `{"error":"review_disabled"}` |

判断结果形如 `{"ad":"yes","ad_score":0.98,"part":"text","adult":false,"adult_score":0.01,"profile":false,"model":"v1"}`。`ad` 为 `yes`（是广告）、`no`（不是）或 `unsure`（拿不准），`part` 表示广告在消息（`text`）、名字（`name`）、简介（`bio`）还是频道（`channel`）里，`ad` 为 `no` 时可以为空，分数在 0 到 1 之间，`model` 不能为空。`name` 和 `bio` 是发送者的名字和简介，可能为空；检查申请人时 `text` 为空，单独检查资料时 `text` 和 `name` 都为空；判断服务应当每一样都看，这样名字里的广告也能发现。`channel` 是发送者主页上的频道，没有内容时不带。复核请求里是频道的名称、简介和最新置顶消息的开头，每样一行；`/v1/check` 里只有名称，只在单独检查资料时出现，判断方法与简介相同：可疑时返回 `unsure`，`part` 为 `channel`，不要返回 `yes`。

YaBot 检查群里每一条带文字的消息，编辑后再查一次。表情包和联系人名片也检查：`text` 分别是所属表情包的名称和名片上的名字，不含电话号码。每次先只发正文和名字，`bio` 留空。`profile` 的含义：`/v1/check` 在需要看发送者的资料才能判断时返回 `true`，也就是正文本身拿不准，或正文可能在让人看资料（例如“看我简介”）；`/v1/review` 只在正文让人看资料时返回 `true`。只有名字拿不准，或只因成人内容拿不准时，不要返回 `true`：前者会让此人每发一条消息都查询一次资料，后者容易误判普通群友。`/v1/check` 返回 `true` 而 `ad` 不是 `yes` 时，YaBot 会查询简介和频道，连同正文和名字请求复核。`/v1/check` 没认出来、复核时才为 `true` 的，如果 `ad` 不是 `yes`，YaBot 会查到资料后再请求一次复核。`/v1/check` 的 `profile` 为 `true`，但群里关闭了 AI 复核或复核失败时，YaBot 改为带上简介再请求一次 `/v1/check`。复核时认为正文在让人看资料、而 `bio` 和 `channel` 都为空的，应返回 `unsure`，否则这类消息不会留下记录。其余情况下后续请求失败时，沿用上一次成功的结果，例如第二次复核失败就用第一次复核的结果。不返回 `profile` 时，YaBot 不会把简介和频道与消息一起检查，也不会报错；下面的单独检查不受影响。

单独检查资料：在开启了 AI 复核的群里，消息正常时，YaBot 一般每人每天还会看一次发送者的资料，请求 `/v1/check` 时 `text` 和 `name` 为空字符串，只有 `bio` 和 `channel`（为空时不带 `channel`）。`ad` 不是 `no` 时，再连同正文、名字和频道的其他内容请求 `/v1/review`，结果与其他检查一样按群的设置处理；这次复核失败时，消息按正常处理。

每个响应不超过 4 KB，请求最大约 30 KB。YaBot 同时最多发送 8 个判断请求和 4 个复核请求，每个都须在时限内返回。消息多到判断服务跟不上时，超出的消息不检查，照常放行，指标 `yabot_ads_dropped_total` 和 `yabot_ads_checks_total{outcome="canceled"}` 会增加。检查消息和申请人时，只有 `ad` 为 `unsure`，或 `profile` 为 `true` 而 `ad` 不是 `yes`，YaBot 才请求复核，维护者页面的测试可以选择总是复核。检查申请人的时间与 Turnstile 核验合计不超过 8 秒，超过就照常通过，因此 AI 服务要在几秒内返回才对入群申请有效。第一次判断失败时，消息或申请人会放行；第一次复核就失败时，以判断结果为准，申请人会放行。

> **注意**：使用复核时，消息正文、发送者和申请人的名字和简介，以及发送者主页上的频道内容，会离开你的服务器，发给你选用的 AI 服务。内置隐私政策对此有概括说明。判断服务不应保存收到的内容或写入日志，因为用户删除数据时，YaBot 无法删除这些副本。可以在内存中记住 AI 服务对名字和简介的评分，最多 24 小时，并且只存哈希。建议这样做：名字随每条消息一起发送，名字被判为 `unsure` 的人，每发一条消息就会请求一次复核。请求不带凭据，判断服务只应监听本机环回地址。

## 运维

### 常用命令

在 `/opt/yabot` 中执行：

```sh
docker compose up -d                   # 启动；修改 .env 或 docker-compose.yml 后也使用此命令
docker compose restart                 # 重启；修改 config.toml 后使用此命令
docker compose stop                    # 停止
docker compose logs --tail=100 -f      # 查看日志
curl -i http://127.0.0.1:9090/healthz  # 健康检查
```

> **注意**：
>
> - 原地编辑（例如 `nano`）`config.toml` 后执行 `restart`；使用 `sed -i` 或面板在线编辑等会替换文件的方式修改后，执行 `docker compose up -d --force-recreate`。
> - `.env` 只在创建容器时读取，修改后执行 `docker compose up -d`。
> - 重启不会重复审批。停机时间过长时，超过处理时限的申请留给群管理员手动审批。

### 升级

有新版本时，YaBot 私聊通知所有维护者（需要先向 bot 发送过 `/start`）。点击消息中的「更新」即可，容器不会重启；也可以[自动更新](#自动更新)。切换时服务停顿片刻，新的网页请求通常会等待片刻后完成，个别请求可能需要重试。启动后约一两分钟检查一次，之后每小时检查一次。

以下情况只能[用镜像升级](#用镜像升级)：

- 当前版本还没有更新按钮（从这类版本第一次升级时）。
- 使用自行构建的程序，或 `-rc` 等预发布镜像。
- `update.check = false`。
- 新版本更换了签名密钥（正式版的发布说明会写明）。旧版本此时收不到通知，日志中的 `update check failed` 每次都带有 `manifest signature does not match`。使用滚动更新时，如果正好在发布新版本，检查也会失败，发布完成后会自行恢复。

#### 用按钮更新

1. [查看并记录运行中的版本](#查看运行中的版本)（回滚时需要），并备份配置：`cp config.toml config.toml.bak`。
2. 点击「更新」。新版本下载并通过检查后才会切换，下载或检查失败不影响正在运行的服务。
3. 如果提示会升级数据库，确认可以接受提示中的后果后，点击「继续更新」。切换时会自动生成快照 `data/backup/yabot-premigrate-*.db`。
4. 收到「已更新到 …」后，再按新版本的 `deploy/config.example.toml` 添加新配置项，然后重启。

新版本正常运行约一两分钟后才算更新完成，随后发出「已更新到 …」。在此之前退出时，容器重启后会自动退回之前的版本并通知维护者。以下情况不会自动退回：

- 新版本已经升级过数据库。日志会出现 `cannot roll back the unconfirmed release`，YaBot 继续尝试启动新版本。一直无法启动时，请按[回滚](#回滚)处理。
- 新版本卡住但没有退出。执行 `docker compose restart` 后会退回；已经升级过数据库时不会退回，同样按[回滚](#回滚)处理。

> **注意**：
>
> - 收到「已更新到 …」之前，不要重启容器，否则可能退回旧版本（再点一次「更新」即可）；也不要添加新版本才有的配置项，否则旧版本无法启动，自动退回会失效。
> - 通知偶尔可能发不出来。日志中出现新版本的 `release confirmed` 同样表示更新已完成。
> - 按钮更新不改变 `docker-compose.yml` 和镜像。`docker ps` 显示的仍是镜像版本，请按[查看运行中的版本](#查看运行中的版本)确认实际版本。镜像中的系统文件（例如 CA 证书）只能用镜像升级更新。

#### 选择更新通道

在 Mini App 的「维护者」→「程序更新」中选择，对整个 bot 生效：

- **稳定版**（默认）：只提示正式发布的版本。
- **滚动更新**：提示 `main` 分支最新的开发版本，版本号形如 `v1.2.1-edge.57`。使用 `edge` 镜像时默认为此项。

切换后，以前收到的「更新」按钮仍然有效。

> **警告**：开发版本没有经过发版确认，也没有对应的固定版本镜像，出问题时可能只能等待修复。需要稳定运行时请使用稳定版。从滚动更新切回稳定版不会降级，要等更高的稳定版发布后才会更新。

#### 自动更新

在 Mini App 的「维护者」→「程序更新」中打开「自动更新」，默认关闭。打开时立即检查一次，之后每次检查到新版本都直接安装，切换前后各私聊通知所有维护者一次：「开始更新到 …」和「已更新到 …」。

以下情况不会自动安装，而是私聊发送带按钮的消息，由维护者决定：

- 新版本会升级数据库。
- 已发现的新版本下载失败、没有通过检查或切换失败。
- 正在发送公告，或另一个更新正在进行。
- 该版本启动失败，刚刚退回。重启容器后会再自动试一次，不想再试时请先关闭自动更新。

> **警告**：自动更新后什么时候会自动退回，与[用按钮更新](#用按钮更新)相同：只有新版本在确认成功（日志出现 `release confirmed`）之前退出、并且没有升级过数据库时才会退回，之后出现的问题需要手动处理。bot 一直没有反应时，执行 `docker compose restart`。同时使用滚动更新时，未经发版确认的开发版本也会直接安装。每次修改 `config.toml` 后请保留一份备份。回滚前先确定之前运行的版本：「已更新到 …」消息可能漏发，请同时查看日志里每次启动时 `starting YaBot` 一行的 `version`。

#### 用镜像升级

1. [查看并记录运行中的版本](#查看运行中的版本)（回滚时需要），并备份配置：`cp config.toml config.toml.bak`。
2. 对照新版本的 `deploy/config.example.toml` 修改 `config.toml`。更换版本时同时修改 `docker-compose.yml` 中的 `image`。
3. 拉取并启动新版本：

   ```sh
   docker compose pull
   docker compose up -d
   docker compose logs --tail=100 -f
   ```

新版本需要迁移数据库时，会在迁移前自动生成快照 `data/backup/yabot-premigrate-*.db`。

> **注意**：镜像版本变化后，以镜像为准，之前更新安装的版本不再使用。请不要换成比运行中的版本更旧的镜像，需要退回时按[回滚](#回滚)操作。

#### 查看运行中的版本

以 root 身份执行：

```sh
readlink "/proc/$(docker inspect --format '{{.State.Pid}}' "$(docker compose ps -q yabot)")/exe"
```

输出以 `release/v1.2.3/yabot` 结尾，表示正在运行更新安装的 v1.2.3（开发版本形如 `v1.2.1-edge.57`）；输出 `/usr/local/bin/yabot`，表示正在运行镜像自带的版本，此时再查看镜像的版本号：

```sh
docker inspect --format '{{index .Config.Labels "org.opencontainers.image.version"}}' "$(docker compose ps -q yabot)"
```

输出不是 `1.2.3` 形式的正式版本号时（例如 `edge`），改为记录镜像的 digest：

```sh
docker image inspect --format '{{index .RepoDigests 0}}' "$(docker inspect --format '{{.Image}}' "$(docker compose ps -q yabot)")"
```

### 回滚

1. 将 `docker-compose.yml` 中的 `image` 改为升级前记录的版本，例如 `inkcrow/yabot:1.2.3`（镜像标签不带版本号开头的 `v`；记录的是 digest 时，直接填写 `inkcrow/yabot@sha256:…`），然后执行 `docker compose pull`。拉取失败时不要继续：更新安装的开发版本（`v1.2.1-edge.57`）没有对应的镜像，不能用此方法退回。开发版本无法启动时，等修复发布后，将 `image` 改为 `inkcrow/yabot:edge`，再执行 `docker compose pull` 和 `docker compose up -d`。
2. 停止容器：`docker compose stop`。
3. 删除更新安装的版本：`rm -rf data/release`。
4. 还原配置：`cp config.toml.bak config.toml`（旧版本无法识别新配置项，会报 `unknown TOML keys`）。如果打开了自动更新，还要在 `config.toml` 的 `[update]` 中设置 `check = false`，否则启动后会自动装回刚退掉的版本。等修复版本发布后再改回 `true` 并重启。
5. 如果新版本修改过数据库结构，使用[恢复](#恢复)脚本换回本次升级生成的迁移前快照 `yabot-premigrate-*.db`，脚本会同时启动容器。否则执行 `docker compose up -d`。不确定时先直接启动：旧版本拒绝启动，且日志中出现 `store migration component … binary knows version …`，说明需要恢复快照。

> **警告**：
>
> - 必须先完成前 4 步再恢复快照。顺序颠倒时，新版本会再次迁移该快照。
> - 快照之后写入的数据会丢失。
> - 迁移前快照同样按 `store.backup_keep`（默认 7）清理，需要回滚时请尽快操作。

### 恢复

恢复到与快照对应的版本：每日快照对应生成时[运行的版本](#查看运行中的版本)，迁移前快照 `yabot-premigrate-*.db` 对应升级**之前**的版本。在其他机器恢复时，将 `image` 设为该版本（非正式版使用当时记录的 digest；更新安装的开发版本没有 digest，使用不早于它的 `inkcrow/yabot:edge`，并先执行 `docker compose pull`），不要复制 `data/release/`。

快照也会恢复当时的自动更新开关。不希望启动后自动安装新版本时，先在 `config.toml` 的 `[update]` 中设置 `check = false`，确认恢复无误后再改回 `true` 并重启。

在维护窗口内以 root 身份执行，将 `snapshot` 改为要使用的快照（`data/backup/` 中的文件或从异机取回的文件）：

```sh
(
  set -eu
  cd /opt/yabot
  snapshot=/opt/yabot/data/backup/yabot-20261208T020000.000Z.db
  test -s "$snapshot"
  docker compose stop
  saved=$(mktemp -d /opt/yabot/restore-old.XXXXXXXX)
  for file in yabot.db yabot.db-wal yabot.db-shm; do
    if [ -e "data/$file" ]; then mv "data/$file" "$saved/"; fi
  done
  install -o 65532 -g 65532 -m 0600 "$snapshot" data/yabot.db
  docker compose up -d
)
```

脚本会将旧数据库连同 `-wal`、`-shm` 一起移出（只替换 `yabot.db` 时，残留的 WAL 会被应用到恢复后的数据库）。

恢复后：

1. 执行 `curl -i http://127.0.0.1:9090/healthz`，确认返回 200。
2. 使用另一个账号在测试群申请入群并完成验证，申请被批准才表示恢复成功（`/healthz` 只反映进程和数据库状态）。
3. 删除移出的旧数据库 `/opt/yabot/restore-old.*`。其中包含用户数据，不受保留期清理。
4. 处理快照带回的已删除数据：
   - 快照之后删除过个人数据的用户，需要再次选择「删除我的数据」。
   - bot 已不在该群：YaBot 确认退群后会将该群移出管理入口，并按退群后的保留期（默认 30 天）清理该群数据。
   - bot 仍在该群（例如删除后又被重新加入）：群主需要再次选择「删除本群数据」。

> **警告**：不要在生产服务器上演练恢复。演练应使用另一台机器、测试 bot（不得使用生产 token）和一个子域名；将该子域名添加到 Turnstile widget 的 hostname，并作为演练机的 `http.public_base_url`。演练结束后先执行 `docker compose down`，再删除快照、`data/` 和移出的旧数据库（其中包含生产用户数据）。

## 故障排查

### 监控信号

YaBot 不提供告警系统，admin 端口仅监听本机。使用以下命令查看指标、日志和健康状态。计数器在每次重启后归零，判断增长需比较同一次运行中的两次读数。

```sh
curl -s http://127.0.0.1:9090/metrics |
  grep -E '^yabot_(store_batch_aborts_total|maintainer_alerts_total|clock_skew_seconds|sender_(gate_paused|requests_total)|ingress_dead_letters_total)'
docker compose logs --tail=100
curl -i http://127.0.0.1:9090/healthz
```

| 信号 | 表现 | 处理 |
| --- | --- | --- |
| store 故障 | 日志出现 `store entered fault state`，此前有 `store batch failed`；`yabot_store_batch_aborts_total` 增长。进程退出后由 Docker 重启 | 检查磁盘空间、`data/` 的属主和权限、磁盘 I/O |
| 验证服务故障 | 维护者收到故障推送（已配置状态频道时同时发到频道），恢复后收到恢复通知 | 使用正式 widget 完成一次验证，检查服务器到 Cloudflare 的网络。收不到推送时，检查「故障推送」中的「私信所有维护者」是否关闭、私聊和频道权限、`yabot_maintainer_alerts_total`，以及日志中的 `maintainer alert not delivered`、`maintainer alert dropped` |
| 广告判断服务故障 | 维护者收到广告判断服务或 AI 复核连续失败的推送（已配置状态频道时同时发到频道），恢复后收到恢复通知 | 在维护者页面的「广告判断」查看服务状态，并检查判断服务自己的日志。YaBot 日志中的 `classifier request failed` 会给出原因。判断失败期间消息会放行，只有复核失败时以判断结果为准 |
| 时钟偏差 | `yabot_clock_skew_seconds` 绝对值超过 2 秒，日志出现 `Telegram clock skew exceeds threshold` | 检查 NTP，同步系统时钟 |
| 全局 429 暂停 | `yabot_sender_gate_paused{scope="global"}` 为 1，`/healthz` 返回 503 和 `degraded: sender globally paused until …` | 无需重启，暂停结束后自动恢复。频繁出现时，查看 `yabot_sender_requests_total` 中 `outcome="retry"` 的增长并减少出站请求 |
| 死信 | `yabot_ingress_dead_letters_total` 增长，日志出现 `update moved to dead letter` | 根据日志中的更新类型和错误定位原因，并在 Telegram 中检查受影响的申请。死信默认保留 30 天 |

### 常见问题

- **getMe 返回 401 或 404**：401 表示 token 错误，请检查 `.env`。404 表示 token 格式错误，或 `telegram.api_server` 配置错误（默认 `https://api.telegram.org`）。修改后执行 `docker compose up -d`。
- **更新失败**：日志中的 `update failed` 写明原因。下载失败时，检查服务器到 GitHub 的网络；`data/` 所在分区不能以 `noexec` 挂载，也不能写满。处理后点击消息中的「重试」或「更新」。
- **Turnstile 提示 hostname 不符**：widget 的域名须与 `http.public_base_url` 的域名一致，site key 和 secret 须来自同一个正式 widget。
- **页面返回 502**：YaBot 未运行（用 `docker compose ps` 检查），或反向代理无法访问 `127.0.0.1:8080`。
- **恢复或重启后收不到申请**：`/healthz` 正常但日志持续出现 `retry deleting Telegram webhook` 时，YaBot 尚未开始拉取更新，请检查服务器到 Telegram 的网络。
- **Mini App 无法打开**：检查 DNS、证书和 BotFather 中的 Main Mini App URL。直接访问 `https://yabot.example.com/s/`，无法打开时查看反向代理和 YaBot 的日志。
- **启动时报数据库权限错误**：`data/` 及其中的文件须属于 65532：`chown -R 65532:65532 /opt/yabot/data`。
- **收不到入群申请，或申请未弹出验证页**：依次确认 Guard Mode 已开启；群中已将该 bot 指派为入群审核 bot；测试用的邀请链接需要审批；bot 是群管理员且有邀请用户和限制成员权限；getMe 返回 `"supports_join_request_queries":true`；日志中没有 409。
