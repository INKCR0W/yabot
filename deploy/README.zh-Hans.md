# YaBot 运维手册

[English](README.md)

YaBot 以 Docker 镜像 `inkcrow/yabot` 发布。服务器上一个目录就是一个实例：配置、机密、数据库和备份都放在这个目录里，容器只负责运行。下文以 `/opt/yabot` 为例，`yabot.example.com` 一律换成你自己的域名。

## 1. 上线前检查

- [ ] 服务器装好 Docker 和 Compose 插件（`docker compose version` 能输出版本）。
- [ ] 有一个能做 HTTPS 反向代理的 Web 服务器，比如 1Panel 的 OpenResty、宝塔的 Nginx，或者自己装的 Nginx（第 3 节）。
- [ ] 按第 2 节配好 BotFather。
- [ ] 在 Cloudflare 建一个正式的 Turnstile widget，hostname 填你的域名。`http.public_base_url`、`turnstile.hostname` 和 widget 必须是同一个域名。Cloudflare 的公开测试 key 过不了后端的绑定核对，只能用正式 widget 的 site key 和 secret。
- [ ] DNS 指向服务器，入站开放 TCP 80 和 443。域名托管在 Cloudflare 的话，用灰云（DNS only）直连最简单；要开橙云，必须按第 3 节配好真实 IP，否则 YaBot 看到的客户端 IP 全是 Cloudflare 节点，按 IP 限流会把很多用户算进同一个桶。装好后打开 `https://yabot.example.com/s/`，确认页面能出来、证书有效。
- [ ] 配好备份的异机同步（第 7 节），确认每天的快照确实传到了异机，并在另一台机器上做一次恢复演练。
- [ ] 把维护者的 Telegram 用户 ID 写进 `maintainer.user_ids`。维护者要先私聊 bot 发一次 `/start`，否则 bot 没法给他发私信。要用状态频道的话，先把 bot 设成频道管理员（给发消息和邀请用户的权限），再到 Mini App 的「故障推送」里填频道。
- [ ] 同一个 bot token 只能跑一个实例，测试机也算（第 9 节）。

## 2. BotFather 配置

- [ ] 打开 Guard Mode、Allow Groups、Group Privacy。
- [ ] Main Mini App 的 URL 设为 `https://yabot.example.com/s/`。
- [ ] 默认管理员权限设为邀请用户和限制成员（`invite_users`、`restrict_members`）。YaBot 每次启动也会自动设一遍。
- [ ] 隐私政策链接设为 `https://yabot.example.com/s/privacy`。内置页面展示完整政策，说明可配置的默认保留安排、如何删除个人和群数据，以及备份恢复和服务日志的删除限制。日志保留期由运营者在宿主机上设置（见第 4 节），本手册建议保留 30 天。启用异机备份时，按本手册要求保留 7 天。隐私问题可通过[仓库 issue](https://github.com/INKCR0W/yabot/issues) 反馈。
- [ ] Inline、Secretary、Bot-to-Bot、Threaded、Guest、Bot Management 保持关闭。
- [ ] 清掉以前留下的命令菜单（见下）。

YaBot 自己管 4 份命令菜单：`all_private_chats` 作用域里的 `/start`，`all_chat_administrators` 作用域里的 `/ban`、`/unban`，每个作用域各有默认语言（`language_code` 为空）和 `zh` 两份。`telegram.commands = true` 时写入这 4 份，`false` 时删掉这 4 份。

其他作用域和语言的菜单 YaBot 不管。这个 token 以前在别处设过菜单的，要自己按原来的作用域和语言删掉。下面的脚本运行时会提示输入 token（输入不回显），token 不会留在 shell 历史和进程参数里。照着示例，按遗留菜单的作用域（`default`、`chat`、`chat_administrators`、`chat_member`、其他语言等）和群 ID 写（`chat_member` 还要用户 ID），每份菜单一行。成功打印 `"ok":true`，失败会打印 Telegram 给的原因。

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

## 3. 反向代理与 HTTPS

YaBot 只监听本机的 `127.0.0.1:8080`，对外由你的 Web 服务器负责 HTTPS 并转发过来。用什么都行，满足四条：

1. **在同一台机器上，转发到 `http://127.0.0.1:8080`。** YaBot 只认来自 127.0.0.1 的代理头。如果面板把 Nginx 跑在不用宿主机网络的容器里，它的 127.0.0.1 是容器自己，会一直 502。
2. **把用户 IP 加到 `X-Forwarded-For`。** YaBot 取这个头最右边的值当用户 IP 做限流。一定要显式设置：Nginx 不设的话会把用户自己带来的头原样转发，IP 就能被伪造。
3. **对外是 HTTPS。** Telegram 的 Mini App 只能用 https 打开。
4. **访问日志不记原始请求目标和来源页。** 私信验证链接带一个 `?t=` 票据。默认的访问日志（比如 Nginx 的 `combined` 格式）会把它连同完整请求行存下来，旧版或第三方页面还可能在 `Referer` 里带上它。给这个站点换一个不含 `$request` 和 `$http_referer` 的日志格式（路径用 `$uri`），或者直接关掉访问日志。

通用的 Nginx 写法：

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    access_log off;   # 请求行里可能带 ?t= 票据
}
```

不要加 gzip 或改写 `Content-Security-Policy`，YaBot 自己会处理压缩和安全头。

- **1Panel**：网站 → 创建网站 → 反向代理，主域名填你的域名，代理地址填 `http://127.0.0.1:8080`。建好后在网站的 HTTPS 设置里申请证书并开启 HTTPS。
- **宝塔**：网站 → 添加站点（填域名，不建数据库和 FTP），然后在站点设置的「反向代理」里加一条，目标 URL 填 `http://127.0.0.1:8080`；在「SSL」里申请 Let's Encrypt 证书并开启强制 HTTPS。

建好后打开面板生成的配置看一眼，确认有 `X-Forwarded-For` 那一行（值是 `$proxy_add_x_forwarded_for` 或 `$remote_addr` 都可以）。

### 开 Cloudflare 橙云时

橙云下连到服务器的是 Cloudflare 节点，要让 Nginx 先从 `CF-Connecting-IP` 还原出用户 IP。在网站配置的 server 块里加上 Cloudflare 的全部 IP 段（以 https://www.cloudflare.com/ips/ 为准，它变了要跟着改），再把反代的 `X-Forwarded-For` 改成 `$remote_addr`：

```nginx
set_real_ip_from 173.245.48.0/20;   # 每个 Cloudflare IP 段一行，IPv4 和 IPv6 都要
set_real_ip_from 2400:cb00::/32;
real_ip_header CF-Connecting-IP;

location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $remote_addr;
    proxy_set_header X-Forwarded-Proto $scheme;
    access_log off;   # 请求行里可能带 ?t= 票据
}
```

只信 Cloudflare 的 IP 段，绕过 CDN 直连服务器的人就伪造不了这个头。最好再在防火墙上把 80、443 只对这些 IP 段开放。证书可以用 Cloudflare 的源服务器证书（私钥只在创建时显示一次，当场存好），SSL/TLS 模式设成「完全（严格）」；也可以在面板里用 Cloudflare API Token 走 DNS 验证申请 Let's Encrypt。

## 4. 首次部署

用 root 在服务器上执行（`sudo -i`）。`ref` 决定文件从哪个分支或标签下载，`tag` 决定镜像，两者必须对应。默认是 main 分支配 `edge` 镜像（目前还没有发布正式版）。有正式版之后，用正式版标签配同版本镜像，比如 `ref=v1.2.3 tag=1.2.3`。这段命令任何一步失败就停下，`.env` 已存在时什么也不做：

```sh
install -d -m 0750 /opt/yabot
cd /opt/yabot
(
  set -e
  test ! -e .env
  ref=main tag=edge   # 正式版：ref=v1.2.3 tag=1.2.3
  base="https://raw.githubusercontent.com/INKCR0W/yabot/$ref/deploy"
  install -d -o 65532 -g 65532 -m 0700 data
  curl -fsSL "$base/docker-compose.yml" -o docker-compose.yml
  sed -i "s|^\( *image: inkcrow/yabot:\).*|\1$tag|" docker-compose.yml
  grep -q "image: inkcrow/yabot:$tag\$" docker-compose.yml
  curl -fsSL "$base/config.example.toml" -o config.toml
  chmod 0644 config.toml
  env=$(curl -fsSL "$base/env.example")
  (umask 077; printf '%s\n' "$env" > .env)
  openssl rand -base64 32
)
```

`data/` 要属于 65532，那是镜像里运行 YaBot 的非 root 用户。这段命令会把 `docker-compose.yml` 里的 `image` 改成 `inkcrow/yabot:$tag`，替换文件默认的 `latest`（最新正式版）。文件和镜像不要混用不同版本：YaBot 不认识的配置项会让启动校验失败，main 的配置配正式版镜像（或者旧正式版的配置配改过配置项的新镜像）都会起不来。

然后改两个文件（`nano .env`、`nano config.toml`）：

- `.env`：`YABOT_TELEGRAM_TOKEN`、`YABOT_TURNSTILE_SECRET`，以及 `YABOT_HMAC_KEY`（填上面 `openssl` 生成的那串，另外存一份，迁机和恢复时还要用）。日志时间默认跟随本机时区，想用别的时区就在 `.env` 里加一行 `TZ=Asia/Shanghai` 这样的设置。
- `config.toml`：`http.public_base_url`、`turnstile.hostname`、`turnstile.site_key`、`maintainer.user_ids`。

启动有两种方式，选一种：

- **在 1Panel 里**：容器 → 编排 → 创建编排 → 路径选择，选 `/opt/yabot/docker-compose.yml`。之后在 1Panel 里就能启停、看日志。
- **命令行**：在 `/opt/yabot` 里执行 `docker compose up -d`。

同一个实例只用一种方式管理。两边各起一个容器的话，后起的那个拿不到数据目录的锁，会一直重启。

最后在宿主机上设置日志保留期。日志里带 `user_id` 和 `chat_id`，按宿主机的保留设置清理。下面的命令采用本手册建议的 30 天保留期，对整台机器的所有服务生效。

```sh
install -d /etc/systemd/journald.conf.d
printf '[Journal]\nMaxRetentionSec=30day\nMaxFileSec=1day\n' > /etc/systemd/journald.conf.d/retention.conf
systemctl restart systemd-journald
```

装了 rsyslog 的系统（比如 Ubuntu）会把同样的日志写进 `/var/log/syslog`，要确认它的 logrotate 轮换周期也不超过 30 天。

## 5. 启动、停止与日志

在 `/opt/yabot` 里执行（用了 1Panel 的话，在编排页面点对应按钮也一样）：

```sh
docker compose up -d                   # 启动；改了 .env 或 docker-compose.yml 后也用它
docker compose restart                 # 重启；改了 config.toml 后用它
docker compose stop                    # 停止
docker compose logs --tail=100 -f      # 看日志
curl -i http://127.0.0.1:9090/healthz  # 健康状态
```

`config.toml` 改完 `restart` 就生效（前提是原地编辑，比如 `nano`；用 `sed -i` 或面板在线编辑这类会替换文件的方式改的，要用 `docker compose up -d --force-recreate`）；`.env` 只在创建容器时读取，改完要 `up -d`。

启动时日志的顺序：

- 先是 `starting YaBot`，然后是 `Telegram getMe succeeded`。如果里面 `"supports_join_request_queries":false`，YaBot 会告警但照常启动，这时去 BotFather 看 Guard Mode 有没有开。
- getMe 碰到 401 或 404（token 错，或 `telegram.api_server` 错），会记一条带原因的错误并退出，Docker 会不停重启它，改好配置再 `up -d` 就行。碰到网络错误、5xx、429 这类临时问题，会记 `Telegram getMe failed; retrying` 然后等一会儿再试：从 1 秒开始翻倍，最多 1 分钟；Telegram 给了更长的 `retry_after` 就按它的来。一直等到成功或被停止，不会退出。
- 接着打开数据库、跑迁移，然后依次启动 admin、store、dispatcher、scheduler、authz、sender、租户服务、guard、janitor、HTTP、ingress 和 `bot_setup`，每个组件都有一条 `component start finished`。ingress 开始拉取前会删掉已有的 webhook，不会丢弃待处理的更新。
- `bot_setup` 在后台设置命令菜单、私聊左下角的 **Settings** 按钮和默认管理员权限，不会耽误服务开始处理申请。哪一项失败会记 `Telegram bot setting failed; will retry`，指出是哪一步，之后自动重试；全部设好记 `Telegram bot settings applied`。

停止时组件按启动的逆序停下，每个最多等 10 秒，最后记 `YaBot stopped`；compose 给了 170 秒的宽限。重启不会重复审批：已经落库的状态启动时从 SQLite 恢复，还没确认的更新 Telegram 会重新投递。但不论是停机前没处理完的，还是停机期间新来的申请，等恢复拉取时如果已经超过处理窗口（Telegram 交给 YaBot 的申请是 9 秒；没交给 YaBot、要私信验证的申请约 4 分半），都会记为错过（`result="missed"`），留给群管理员手工审批；已经弹出过验证页或发过私信的申请会从库里恢复，不受这个窗口限制；私信申请已作出的决定也会照常发出。Telegram 交给 YaBot 的申请，如果在拉起验证页之前就作出了决定、决定已落库但还没发出就停机，超过 9 秒后同样记为错过；拉起验证页之后作出的决定，重启后照常发出。

进程崩溃或报错退出后，Docker 会自动拉起：间隔从 0.1 秒开始翻倍，最多 1 分钟。启动失败时，用 `docker compose logs` 找当次启动的第一条错误。

## 6. 升级与回滚

`docker-compose.yml` 里默认是 `inkcrow/yabot:latest`（最新正式版），首次部署的命令会把它换成你选的标签。也可以写具体版本，比如 `inkcrow/yabot:1.2.3`；`edge` 是 main 分支的最新构建。升级：

```sh
docker compose pull
docker compose up -d
docker compose logs --tail=100 -f
```

新版本要迁移数据库时（第一次部署时空库也算），store 会先做一份快照再迁移，日志里是带文件路径的 `store backup published`，快照在 `data/backup/`，文件名形如 `yabot-premigrate-YYYYMMDDThhmmss.sssZ-<12 位十六进制>.db`。每个迁移完的组件记一条 `store component migrated`。上次升级中途失败、这次重试时，可能看到 `reusing store backup before migration`，表示沿用了上次的快照。

回滚：把 `docker-compose.yml` 里的 `image` 改成旧版本号，再 `docker compose pull && docker compose up -d`。如果新版本改过数据库结构，旧版本会拒绝启动，日志里是 `store migration component … binary knows version …`。这时先改好 `image` 并 `pull`，再按第 7 节的恢复脚本换回那份迁移前快照（`data/backup/yabot-premigrate-*.db`），脚本最后的 `up -d` 启动的就是旧版本。顺序不能反：先恢复、后改版本的话，新版本会把快照再迁移一遍。快照之后写入的数据会丢掉。数据库结构没变的话，直接用现在的库启动就行。迁移前快照放了 `store.backup_keep` 天（默认 7 天）以后，会在每天备份时被删掉；短时间内连续升级多次时，新的迁移也只留最近 `store.backup_keep` 份。需要回滚时，尽快确认本地或异机上还有可用的迁移前快照。

升级前对照新版的 `config.example.toml` 检查自己的 `config.toml`。出站不再统一限速 25 次/秒的版本，要把 `[sender]` 整段换成新示例里的写法：新版本删掉了 `global_rps` 和 `global_burst`，新增 `message_rps`、`message_burst`、`message_workers`，旧配置里还留着 `global_rps`、`global_burst` 会启动失败，日志写明 `unknown TOML keys`；只留 `workers = 16` 之类的旧配额、其余用新默认值，也会因配额校验不通过而启动失败。回滚到旧版本时，`[sender]` 也要换回旧写法，旧版本不认识 `message_rps`、`message_burst`、`message_workers`，删掉这几项或换回原来的 `[sender]` 即可。同一版本把 `[http]` 的 `max_inflight` 默认值从 256 提到了 2048；照旧示例写了 `max_inflight = 256` 的，改成 2048 或删掉这一行用默认值。

新版本启动时还会检查两项配置：`retention.guard_history` 必须在 24h 到 720h 之间，`turnstile.timeout` 不能超过 8s。旧配置超出范围会启动失败，日志写明是哪一项（`must be between 24h and 720h`、`must be <= 8s`）。

从 WAL 封顶 64 MB 的版本起，指标 `yabot_store_wal_growing` 改名为 `yabot_store_wal_over_limit`，含义变成 WAL 一直超过这个上限（见第 8 节）。本地按旧名字匹配的检查或告警要跟着改。

## 7. 备份与恢复

YaBot 每天用 `VACUUM INTO` 做一次快照，janitor 每小时检查一次最近有没有快照。快照在 `/opt/yabot/data/backup/`，文件名是 UTC 时间，形如 `yabot-YYYYMMDDThhmmss.sssZ.db`。成功时记 `store backup published`。出现带 `"task":"backup"` 的 `janitor task failed` 时看错误原因：可能是快照没做成，也可能是新快照已经生成、只是后面的步骤（同步目录、删旧快照）失败了。只有看到 `store backup published` 才算这次备份确认成功。

本地每日快照按份数轮换，默认保留 `store.backup_keep` = 7 份，正常运行时约为 7 天。服务停着或备份连续失败时，旧快照会留得更久。

### 异机同步

只同步备份目录里的快照，不要同步正在用的 `data/yabot.db` 和它的 `-wal`、`-shm`。异机上的快照也要在 7 天后删掉，才和隐私页的说法一致。

下面的 rclone 脚本每天先复制新快照，再清理远端超过 6 天的快照。`backup-remote:yabot` 是示例，换成你的远端和路径，S3 要写成 `远端:桶名/前缀`。远端要选能保留文件修改时间、删除后不进回收站的，比如另一台机器的 SFTP（配置时设好 `known_hosts_file`，校验对方主机密钥），或没开版本控制的 S3 兼容存储；否则清理时可能按上传时间算快照的年龄，或者删掉的文件还能从回收站找回来。Google Drive 要给 `rclone delete` 加 `--drive-use-trash=false`。备份目录只有 root 能读，所以用 root 跑：`rclone config` 配好远端，再建一个脚本并手动跑一次，确认远端有文件、没有报错。cron 里的 PATH 通常只有 `/usr/bin:/bin`，rclone 装在别处的话，脚本里写它的完整路径（`command -v rclone` 可查）。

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

最后 `crontab -e` 加一行，每天凌晨 4 点跑：`0 4 * * * /usr/local/sbin/yabot-offsite-backup`。cron 出错没人会通知你，定期核对远端最新和最旧快照的日期。

### 恢复

**演练不要在生产机上做**：下面的脚本会用旧快照替换当前的库，快照之后的设置、名单和申请记录都会丢。演练用另一台机器，并给它一个自己的子域名：DNS 指向演练机，演练机的反代站点、`http.public_base_url`、`turnstile.hostname` 都用这个子域名，并把它加进 Turnstile widget 允许的 hostname。按第 3、4 节装好，`.env` 里填一个按第 2 节配好的测试 bot 的 token，它的 Main Mini App URL 也指向这个子域名。不能用生产 token，否则会和线上实例抢更新（第 9 节）。然后从异机备份取一份快照，按下面的步骤恢复，再用测试 bot 走一遍入群申请（测试群里要把这个测试 bot 指派为入群审核 bot）。演练完把那台机器上的数据删掉。

真正需要恢复时，在维护窗口里用 root 执行。挑一份和当前镜像版本兼容的快照，把下面的 `snapshot` 换成它的完整路径：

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

一定要把旧库连同 `-wal`、`-shm` 一起移走，只替换 `yabot.db` 的话，留下的旧 WAL 会被套到恢复后的库上。

启动后检查健康状态，应该是 HTTP 200、`"healthy":true`：

```sh
curl -i http://127.0.0.1:9090/healthz
```

`/healthz` 正常只说明进程和数据库正常，不代表已经在收入群申请。最后用小号在测试群里申请一次、走完验证，被批准才算恢复成功。确认没问题后，删掉移出来的旧库（`/opt/yabot/restore-old.*`）。它里面有用户数据，不受保留期清理，放着就会一直留着。

灾难恢复或版本升级回滚时，从快照恢复数据库会带回快照之后删掉的数据。快照之后删除过个人数据的用户需要再次选择「删除我的数据」。如果恢复带回了已删除的群数据，且 YaBot 已不在该群，YaBot 核实退群后会将该群从管理入口移除。后台通常按退群后的保留期（默认 30 天）清理该群的数据。如果恢复带回了已删除的群数据，而 YaBot 目前仍在该群（例如删除后又被拉回群），这些数据会按正常使用保留，群主需要再次选择「删除本群数据」。

## 8. 需要关注的信号

没有告警系统，admin 端口只在本机，靠你自己上去看。计数器每次重启归零，看增长要比较同一次运行里两个时间点的读数。

容量参考（压测条件：2 核 2G 容器，模拟 Telegram 往返 30±20 ms）：Telegram 交给 YaBot 的申请能持续处理约 1500 条/秒（申请人都不验证时，会话默认 5 分钟才超时，持续这个速度约 1 分钟后活跃会话达到 `max_active_total` 上限，之后的新申请记为错过）。过载时 YaBot 按最近的平均调用耗时和可用 worker 数估计排队时间，赶不上的新申请直接记为错过（`result="missed"`），留给管理员审批，让已接下的申请尽量在处理窗口内完成；已接下的申请仍可能过期。私信、群里的消息和封禁、解封、删除消息这类管理操作由 YaBot 合计限制在 `message_rps`（默认 30 次/秒，对应 Telegram 公开的发消息限额；管理操作是否计入 Telegram 的限额没有公开说明，YaBot 按计入处理）：私信验证的申请每条都要发一条私信，持续流量下私信验证整体不超过约 30 条/秒，与其他消息同时进行时更少，排不上的申请到窗口过期后记为错过；群主批量操作时也会排队。按钮应答不受这个限制。许多群同时用命令封禁时，移出成员和命令回复各最多等约一分钟，排不上就不发。

```sh
curl -s http://127.0.0.1:9090/metrics |
  grep -E '^yabot_(store_(batch_aborts_total|wal_pages|wal_over_limit)|maintainer_alerts_total|clock_skew_seconds|sender_(gate_paused|requests_total)|guard_closed_total|ingress_(lag_seconds_|settle_seconds_|full_batch_ratio|dead_letters_total))'
docker compose logs --tail=100
curl -i http://127.0.0.1:9090/healthz
```

**store 故障。** 正常不会出现。写库连续 3 批失败会记 `store entered fault state`，进程以错误退出，由 Docker 重启。查之前的 `store batch failed`，看磁盘空间、`data/` 的属主和权限、磁盘 I/O，以及 `yabot_store_batch_aborts_total` 有没有在涨。

**验证服务故障。** 这里只算验证服务本身出错（比如 Cloudflare 不可达），用户没通过不算。判断只在有新的验证结果时进行：某种验证器累计至少错了 3 次、而且离第一次出错已经过了 1 分钟，就推送给维护者（维护者推送开着时）；出错的结果离第一次出错已经过了 5 分钟时，再发一条到状态频道（如果配了），两条可能由同一次结果同时触发。还没到推送条件时，离第一次出错超过 10 分钟才来的新错误会重新开始计数。下一次验证成功时，收到过故障消息的人会收到恢复通知。用正式 widget 走一遍验证，并检查服务器到 Cloudflare 的网络。收不到推送时，查私聊和频道权限、`yabot_maintainer_alerts_total`，以及日志里的 `maintainer alert not delivered`、`maintainer alert dropped`。

**时钟偏差。** `yabot_clock_skew_seconds` 的绝对值应该在 2 秒以内，超过会记 `Telegram clock skew exceeds threshold`。检查 NTP，同步系统时钟。

**WAL 超过上限。** `yabot_store_wal_over_limit` 正常是 0。持续写入时 WAL 超过 16384 页（64 MB）就会从头重新写；从头重写成功后，要等下一次写入，`yabot_store_wal_pages` 才会落回来。连续 20 次 checkpoint 报告的页数都超过上限时变成 1，同时记 `store WAL stays over its size limit`。这通常是有长时间的读事务钉住了旧快照，没法从头重写。写入持续打满时也可能短暂变成 1，因为碰上正在进行的写入时重写会放弃，之后会自己恢复。有一次报告不超过上限就回到 0，并记 `store WAL back within its size limit`。查有没有长时间的读事务，留意磁盘空间。

**全局 429 暂停。** `yabot_sender_gate_paused{scope="global"}` 正常是 0。Telegram 要求等待超过 30 秒，或者入群审批、发消息、其他方法这三类 Telegram 方法都被暂停时变成 1。这期间 `/healthz` 会返回 503，内容里有 `degraded: sender globally paused until …`。服务其实还在正常运行，暂停结束后自动回到 200，不要因此重启。如果反复出现，看 `yabot_sender_requests_total` 里 `outcome="retry"` 的增长（429、5xx 和网络错误都算在这里），想办法减少出站请求。

**错过的入群申请。** `yabot_guard_closed_total{result="missed"}` 没有固定的正常值，按你平时的水平看，突然涨起来时检查全局暂停、入站延迟和是不是有人冲群，并到 Telegram 里看还有没有待处理的申请。

**入站延迟。** 修正后的延迟 p99 目标是 3 秒以内。`yabot_ingress_lag_seconds` 是直方图：隔一段时间取两次，用后一次每个 `vmrange` 桶的计数减去前一次的，从小到大累加，累计到新增样本总数 99% 的那个桶就是 p99 的大致范围（没有新样本就等有流量再看）。超过 3 秒时，检查时钟偏差、到 Telegram 的网络延迟、满批比例和 `yabot_ingress_settle_seconds`。

**满批比例。** `yabot_ingress_full_batch_ratio` 是最近最多 100 次成功拉取里，拉满 100 条的比例。和你平时的水平比较，并结合 `yabot_ingress_settle_seconds` 一起看。入站吞吐受服务器到 `api.telegram.org` 的往返时间（RTT）影响。长轮询串行拉取，每批最多 100 条更新，往返越久，每秒能拉取的更新就越少。可在部署服务器上用 `ping -c 4 api.telegram.org` 测量 RTT。如果 ping 不通，可用 `curl -o /dev/null -s -w '%{time_connect}\n' https://api.telegram.org` 测量 TCP 建连耗时（单位为秒）。只有在满批比例和修正后的入站延迟 p99 持续偏高，且 `yabot_ingress_settle_seconds` 远小于 RTT（瓶颈在网络往返）时，才考虑把实例迁到离 Telegram 更近的机房，例如欧洲的机房。每秒 1000 条更新的设计目标，前提是到 Telegram 的 RTT 不超过 80 毫秒。

**死信。** `yabot_ingress_dead_letters_total` 正常不涨。涨了就看日志里的 `update moved to dead letter`，里面有更新类型和错误原因；查清是哪个处理逻辑或哪种数据反复出错，并到 Telegram 看受影响的申请。死信默认保留 30 天。

**丢弃的命令。** `yabot_commands_total{outcome="dropped"}` 统计没有回复的命令。同一个群的命令逐条执行；一个群的命令突发超过它的队列容量（`dispatch.mailbox_per_entity`，默认 16）时，多出来的命令直接丢弃、不回复，这是设计如此。偶尔增长正常；很多群都在持续增长说明过载，对照上面的其他信号排查。

## 9. 实例与 token

**同一个 token 只能跑一个实例。** 同一个 `data/` 上开第二个实例，会拿不到 `data/yabot.lock` 的锁，直接退出。另一台机器（或者另一个目录）上用同一个 token 再跑一个，两边同时拉更新，Telegram 会返回 409，YaBot 遇到 409 就退出。但 Docker 会把它重新拉起来，两个实例会一直这样互相顶掉，必须手动停掉其中一个。迁机时先在旧机器上 `docker compose down`，再在新机器上启动。

**一台机器跑多个 bot。** 每个 bot 一个目录、一个 token。compose 用目录名区分实例，所以目录名不能重复（`/opt/a/yabot` 和 `/opt/b/yabot` 会被当成同一个）。再建一个目录（比如 `/opt/yabot2`），照第 4 节完整走一遍，`data/` 也要先建好并交给 65532，否则 Docker 会自动建一个 root 的空目录，YaBot 写不进去。然后在它的 `config.toml` 里把 `http.listen`、`admin.listen` 换成另一组没被占用的本机端口（比如 `127.0.0.1:8081`、`127.0.0.1:9091`），再在面板里给它建一个新网站，反代到新的 HTTP 端口。容器里的 `store.dir` 不用改。性能目标按一个实例 1 核 1 GB 算，机器配置要够。

## 10. 常见问题

- **getMe 返回 401 或 404**：401 是 token 不对，检查 `.env`；404 是 token 格式不对，或者 `telegram.api_server` 写错了（默认 `https://api.telegram.org`）。改完 `docker compose up -d`。
- **Turnstile 提示 hostname 不符**：widget 的域名、`http.public_base_url` 里的域名、`turnstile.hostname` 三处要一致，site key 和 secret 要来自同一个正式 widget。
- **打开页面是 502**：YaBot 没在跑（`docker compose ps`），或者反代转发不到 `127.0.0.1:8080`（见第 3 节第 1 条）。
- **恢复或重启后收不到申请**：`/healthz` 正常，但日志里一直是 `retry deleting Telegram webhook`，说明 ingress 还没开始拉取，检查到 Telegram 的网络。
- **Mini App 打不开**：检查 DNS、证书和 BotFather 里的 Main Mini App URL。直接访问 `https://yabot.example.com/s/`，打不开就看反代和 YaBot 的日志。
- **启动报数据库权限错误**：`data/` 和里面的文件要属于 65532（`chown -R 65532:65532 /opt/yabot/data`）。
- **bot 收不到入群申请，或者申请没有弹出验证页**：确认 Guard Mode 已开、群设置里已把这个 bot 指派为入群审核 bot、测试用的邀请链接需要审批、bot 是群管理员且有邀请用户和限制成员的权限、getMe 返回 `"supports_join_request_queries":true`、日志里没有 409。

## 11. 发布镜像

镜像由 GitHub Actions 构建（`.github/workflows/ci.yml`）：先跑检查，通过后推到 Docker Hub。push 到 `main` 推 `edge`；推 `v1.2.3` 这样的标签，推 `1.2.3`、`1.2` 和 `latest`。仓库的 Settings → Secrets and variables → Actions 里要配 `DOCKERHUB_USERNAME` 和 `DOCKERHUB_TOKEN`。

发正式版：

```sh
git tag -a v1.2.3 -m "Release v1.2.3"
git push origin v1.2.3
```

需要手动发布时，在仓库根目录执行：

```sh
docker buildx create --use   # 第一次手动发布时执行，多架构构建需要
docker login -u inkcrow
docker buildx build -f deploy/Dockerfile \
  --platform linux/amd64,linux/arm64 \
  --provenance=false \
  --build-arg VERSION=v1.2.3 \
  -t inkcrow/yabot:1.2.3 -t inkcrow/yabot:1.2 -t inkcrow/yabot:latest \
  --push .
```
