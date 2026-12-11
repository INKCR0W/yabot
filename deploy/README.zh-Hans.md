# YaBot 运维手册

[English](README.md)

YaBot 以 Docker 镜像 `inkcrow/yabot` 发布。服务器上一个目录就是一个实例：配置、机密、数据库和备份都在这个目录里，容器只管运行。下文以 `/opt/yabot` 为例，`yabot.example.com` 一律换成你自己的域名。

## 1. 上线前检查

- [ ] 服务器装好 Docker 和 Compose 插件（`docker compose version` 能输出版本）。
- [ ] 有一个能做 HTTPS 反向代理的 Web 服务器，比如 1Panel 的 OpenResty、宝塔的 Nginx，或者自己装的 Nginx（第 3 节）。
- [ ] 按第 2 节配好 BotFather。
- [ ] 在 Cloudflare 建一个正式的 Turnstile widget，hostname 填你的域名。`http.public_base_url`、`turnstile.hostname` 和 widget 必须是同一个域名。Cloudflare 的公开测试 key 过不了后端的绑定核对，只能用正式 widget 的 site key 和 secret。
- [ ] DNS 指向服务器，入站开放 TCP 80 和 443。域名托管在 Cloudflare 的话，灰云（DNS only）直连最简单。要开橙云，必须按第 3 节配好真实 IP，否则 YaBot 看到的客户端 IP 全是 Cloudflare 节点，按 IP 限流会把很多用户算进同一个桶。装好后打开 `https://yabot.example.com/s/`，确认页面能出来、证书有效。
- [ ] 配好备份的异机同步（第 7 节），确认每天的快照确实传到了异机，并在另一台机器上做过一次恢复演练。
- [ ] 把维护者的 Telegram 用户 ID 写进 `maintainer.user_ids`。维护者要先私聊 bot 发一次 `/start`，否则 bot 没法给他发私信。要用状态频道的话，先把 bot 设成频道管理员（给发消息和邀请用户的权限），再到 Mini App 的「故障推送」里填频道。
- [ ] 同一个 bot token 只能跑一个实例，测试机也算（第 9 节）。

## 2. BotFather 配置

- [ ] 打开 Guard Mode、Allow Groups、Group Privacy。
- [ ] Main Mini App 的 URL 设为 `https://yabot.example.com/s/`。
- [ ] 默认管理员权限设为邀请用户和限制成员（`invite_users`、`restrict_members`）。YaBot 每次启动也会自动设一遍。
- [ ] 隐私政策链接设为 `https://yabot.example.com/s/privacy`。这个内置页面就是完整的隐私政策，写了可配置的默认保留安排、怎么删除个人和群数据，以及备份恢复和服务日志在删除上的限制。日志保留期由运营者在宿主机上设置（第 4 节），本手册建议 30 天；开了异机备份的，按本手册要求保留 7 天。隐私问题到[仓库 issue](https://github.com/INKCR0W/yabot/issues) 反馈。
- [ ] Inline、Secretary、Bot-to-Bot、Threaded、Guest、Bot Management 保持关闭。
- [ ] 清掉以前留下的命令菜单（见下）。

YaBot 自己管 4 份命令菜单：`all_private_chats` 作用域里的 `/start`，`all_chat_administrators` 作用域里的 `/ban`、`/unban`，每个作用域各有默认语言（`language_code` 为空）和 `zh` 两份。`telegram.commands = true` 时写入这 4 份，`false` 时删掉这 4 份。

其他作用域和语言的菜单 YaBot 不管。这个 token 以前在别处设过菜单的，要按原来的作用域和语言自己删掉。下面的脚本会提示输入 token（不回显），token 不会留在 shell 历史和进程参数里。每份遗留菜单写一行，照示例填作用域（`default`、`chat`、`chat_administrators`、`chat_member`、其他语言等）和群 ID，`chat_member` 还要填用户 ID。成功打印 `"ok":true`，失败打印 Telegram 给的原因。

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
2. **把用户 IP 加到 `X-Forwarded-For`。** YaBot 取这个头最右边的值当用户 IP 做限流。要显式设置：Nginx 不设的话会把用户自己带来的头原样转发，IP 就能被伪造。
3. **对外是 HTTPS。** Telegram 的 Mini App 只能用 https 打开。
4. **访问日志不记原始请求目标和来源页。** 私信验证链接带一个 `?t=` 票据。默认的访问日志（比如 Nginx 的 `combined` 格式）会连同完整请求行把它存下来，旧版或第三方页面还可能在 `Referer` 里带上它。给这个站点换一个不含 `$request` 和 `$http_referer` 的日志格式（路径用 `$uri`），或者直接关掉访问日志。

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

不要加 gzip，也不要改写 `Content-Security-Policy`，压缩和安全头 YaBot 自己处理。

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

用 root 在服务器上执行（`sudo -i`）。`ref` 决定从哪个分支或标签下载文件，`tag` 决定镜像，两者必须对应。默认是 main 分支配 `edge` 镜像（还没发布过正式版）。有正式版以后，用正式版标签配同版本镜像，比如 `ref=v1.2.3 tag=1.2.3`。这段命令任何一步失败就停下，`.env` 已存在时什么也不做：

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

`data/` 要属于 65532，也就是镜像里运行 YaBot 的非 root 用户。这段命令会把 `docker-compose.yml` 里的 `image` 从默认的 `latest`（最新正式版）改成 `inkcrow/yabot:$tag`。文件和镜像要用同一个版本：YaBot 遇到不认识的配置项会启动校验失败，main 的配置配正式版镜像，或者旧正式版的配置配改过配置项的新镜像，都起不来。

然后改两个文件（`nano .env`、`nano config.toml`）：

- `.env`：`YABOT_TELEGRAM_TOKEN`、`YABOT_TURNSTILE_SECRET`，以及 `YABOT_HMAC_KEY`（填上面 `openssl` 生成的那串，另外存一份，迁机和恢复时还要用）。日志时间默认跟随本机时区，想用别的时区就在 `.env` 里加一行，比如 `TZ=Asia/Shanghai`。
- `config.toml`：`http.public_base_url`、`turnstile.hostname`、`turnstile.site_key`、`maintainer.user_ids`。

启动有两种方式，选一种：

- **在 1Panel 里**：容器 → 编排 → 创建编排 → 路径选择，选 `/opt/yabot/docker-compose.yml`。之后在 1Panel 里就能启停、看日志。
- **命令行**：在 `/opt/yabot` 里执行 `docker compose up -d`。

同一个实例只用一种方式管理。两边各起一个容器的话，后起的那个拿不到数据目录的锁，会一直重启。

最后在宿主机上设日志保留期。日志里有 `user_id` 和 `chat_id`，按宿主机的保留设置清理。下面的命令按本手册建议的 30 天设置，对整台机器的所有服务生效。

```sh
install -d /etc/systemd/journald.conf.d
printf '[Journal]\nMaxRetentionSec=30day\nMaxFileSec=1day\n' > /etc/systemd/journald.conf.d/retention.conf
systemctl restart systemd-journald
```

装了 rsyslog 的系统（比如 Ubuntu）会把同样的日志写进 `/var/log/syslog`，它的 logrotate 轮换周期也不能超过 30 天。

## 5. 启动、停止与日志

在 `/opt/yabot` 里执行（用了 1Panel 的话，在编排页面点对应按钮也一样）：

```sh
docker compose up -d                   # 启动；改了 .env 或 docker-compose.yml 后也用它
docker compose restart                 # 重启；改了 config.toml 后用它
docker compose stop                    # 停止
docker compose logs --tail=100 -f      # 看日志
curl -i http://127.0.0.1:9090/healthz  # 健康状态
```

`config.toml` 改完 `restart` 就生效，前提是原地编辑（比如用 `nano`）；用 `sed -i` 或面板在线编辑这类会替换文件的方式改的，要用 `docker compose up -d --force-recreate`。`.env` 只在创建容器时读取，改完要 `up -d`。

重启不会重复审批；停机太久时，过了处理窗口的申请记为错过，留给群管理员手工审批。启动失败时，用 `docker compose logs` 找当次启动的第一条错误。

## 6. 升级与回滚

`docker-compose.yml` 里默认是 `inkcrow/yabot:latest`（最新正式版），首次部署的命令会把它换成你选的标签。也可以写具体版本，比如 `inkcrow/yabot:1.2.3`；`edge` 是 main 分支的最新构建。升级前先记下正在运行的镜像的 digest（按容器查，不按标签查：上次 `pull` 成功但没 `up` 的话，标签已经指向新镜像），再备份 `config.toml`，回滚时都要用。备份要在对照新版 `config.example.toml` 改配置之前做：

```sh
docker image inspect --format '{{index .RepoDigests 0}}' "$(docker inspect --format '{{.Image}}' "$(docker compose ps -q yabot)")"
cp config.toml config.toml.bak
```

备份好以后再对照新示例改 `config.toml`，然后升级：

```sh
docker compose pull
docker compose up -d
docker compose logs --tail=100 -f
```

新版本要迁移数据库时（第一次部署的空库也算），store 会先做一份快照再迁移，日志里是带文件路径的 `store backup published`。快照在 `data/backup/`，文件名形如 `yabot-premigrate-YYYYMMDDThhmmss.sssZ-<12 位十六进制>.db`。每个迁移完的组件记一条 `store component migrated`。上次升级中途失败、这次重试时，可能看到 `reusing store backup before migration`，表示沿用了上次的快照。

回滚：把 `docker-compose.yml` 里的 `image` 改成升级前记下的 digest（形如 `inkcrow/yabot@sha256:…`；正式版也可以写旧版本号），把 `config.toml.bak` 换回 `config.toml`（升级时按新示例改过配置的话，旧镜像不认识新配置项，会报 `unknown TOML keys` 起不来），再 `docker compose pull && docker compose up -d`。数据库结构没变的话，直接用现在的库启动就行。新版本改过数据库结构的话，旧版本会拒绝启动，日志里是 `store migration component … binary knows version …`。这时先改好 `image` 并 `pull`，再按第 7 节的恢复脚本换回那份迁移前快照（`data/backup/yabot-premigrate-*.db`），脚本最后的 `up -d` 启动的就是旧版本。顺序不能反：先恢复、后改版本的话，新版本会把快照再迁移一遍。快照之后写入的数据会丢掉。

迁移前快照放满 `store.backup_keep` 天（默认 7 天）后，会在每天备份时被删掉；短时间内连续升级多次，迁移前快照也只留最近 `store.backup_keep` 份。要回滚的话，尽快确认本地或异机上还有可用的迁移前快照。

## 7. 备份与恢复

YaBot 每天用 `VACUUM INTO` 做一次快照，janitor 每小时检查一次最近有没有快照。快照在 `/opt/yabot/data/backup/`，文件名是 UTC 时间，形如 `yabot-YYYYMMDDThhmmss.sssZ.db`。`store backup published` 表示新快照已经写好。同一次如果还有带 `"task":"backup"` 的 `janitor task failed`，是之后删旧快照这类步骤失败了，新快照照样能用来恢复；只有这条失败日志、没有 `store backup published`，说明这次快照没确认发布，按日志里的错误原因检查。

本地快照按份数轮换，默认保留 `store.backup_keep` = 7 份，正常运行时大约 7 天。服务停着或备份连续失败时，旧快照会留得更久。

### 异机同步

只同步备份目录里的快照，不要同步正在用的 `data/yabot.db` 和它的 `-wal`、`-shm`。异机上的快照也要在 7 天后删掉，才和隐私页的说法一致。

下面的 rclone 脚本每天先复制新快照，再清理远端超过 6 天的快照。`backup-remote:yabot` 是示例，换成你的远端和路径，S3 要写成 `远端:桶名/前缀`。远端要能保留文件修改时间、删除后不进回收站，比如另一台机器的 SFTP（配置时设好 `known_hosts_file`，校验对方主机密钥），或者没开版本控制的 S3 兼容存储。不满足的话，清理时可能按上传时间算快照的年龄，或者删掉的文件还能从回收站找回来。Google Drive 要给 `rclone delete` 加 `--drive-use-trash=false`。

备份目录只有 root 能读，所以用 root 跑：先 `rclone config` 配好远端，再建脚本并手动跑一次，确认远端有文件、没有报错。cron 里的 PATH 通常只有 `/usr/bin:/bin`，rclone 装在别处的话，脚本里写它的完整路径（`command -v rclone` 可查）。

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

最后 `crontab -e` 加一行，每天凌晨 4 点跑：`0 4 * * * /usr/local/sbin/yabot-offsite-backup`。cron 出错不会有人通知你，定期核对远端最新和最旧快照的日期。

### 恢复

下面的脚本会用旧快照替换当前的库，所以不要在生产机上演练。演练用另一台机器、另一个子域名和一个测试 bot，不能用生产 token。这个子域名要加进 Turnstile widget 允许的 hostname，并作为演练机的 `http.public_base_url` 和 `turnstile.hostname`。演练用从异机取回的快照，做完先在演练机上 `docker compose down`，再把快照、`data/` 和移出来的旧库都删掉，里面是生产用户的数据。演练机最好用完就销毁；要留着复用的话，它的宿主机日志里也有生产群和申请人的 ID，按第 4 节的日志保留期处理。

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

旧库要连同 `-wal`、`-shm` 一起移走。只替换 `yabot.db` 的话，留下的旧 WAL 会被套到恢复后的库上。

启动后检查健康状态，应该是 HTTP 200、`"healthy":true`：

```sh
curl -i http://127.0.0.1:9090/healthz
```

`/healthz` 正常只说明进程和数据库没问题，不代表已经在收入群申请。最后用小号在测试群里申请一次、走完验证，被批准才算恢复成功。确认没问题后，删掉移出来的旧库（`/opt/yabot/restore-old.*`）。里面有用户数据，保留期清理管不到它，不删就会一直留着。

不管是灾难恢复还是升级回滚，从快照恢复数据库都会带回快照之后删掉的数据：

- 快照之后删除过个人数据的用户，需要再选一次「删除我的数据」。
- 带回的群数据，如果 YaBot 已经不在那个群，YaBot 核实退群后会把该群从管理入口移除，后台通常按退群后的保留期（默认 30 天）清理它的数据。
- 带回的群数据，如果 YaBot 现在还在那个群（比如删除后又被拉回群），这些数据按正常使用保留，群主需要再选一次「删除本群数据」。

## 8. 需要关注的信号

没有告警系统，admin 端口只在本机，要你自己上去看。计数器每次重启归零，看增长要比较同一次运行里两个时间点的读数。

```sh
curl -s http://127.0.0.1:9090/metrics |
  grep -E '^yabot_(store_batch_aborts_total|maintainer_alerts_total|clock_skew_seconds|sender_(gate_paused|requests_total)|ingress_dead_letters_total)'
docker compose logs --tail=100
curl -i http://127.0.0.1:9090/healthz
```

**store 故障。** 正常不会出现。写库连续 3 批失败会记 `store entered fault state`，进程以错误退出，由 Docker 重启。查之前的 `store batch failed`，看磁盘空间、`data/` 的属主和权限、磁盘 I/O，以及 `yabot_store_batch_aborts_total` 有没有在涨。

**验证服务故障。** 验证服务本身出错（比如连不上 Cloudflare）时，YaBot 会推送给维护者，配了状态频道的也会发到频道；恢复后会发恢复通知。处理办法：用正式 widget 走一遍验证，查服务器到 Cloudflare 的网络。收不到推送时，查「故障推送」里的「私信所有维护者」有没有关、私聊和频道权限、`yabot_maintainer_alerts_total`，以及日志里的 `maintainer alert not delivered`、`maintainer alert dropped`。

**时钟偏差。** `yabot_clock_skew_seconds` 的绝对值应该在 2 秒以内，超过会记 `Telegram clock skew exceeds threshold`。检查 NTP，同步系统时钟。

**全局 429 暂停。** `yabot_sender_gate_paused{scope="global"}` 正常是 0。Telegram 要求等待超过 30 秒，或者入群审批、发消息、其他方法这三类 Telegram 方法都被暂停时，它会变成 1。这期间 `/healthz` 返回 503，内容里有 `degraded: sender globally paused until …`。服务其实还在正常运行，暂停结束后自动回到 200，不要因此重启。反复出现的话，看 `yabot_sender_requests_total` 里 `outcome="retry"` 的增长（429、5xx 和网络错误都算在这里），想办法减少出站请求。

**死信。** `yabot_ingress_dead_letters_total` 正常不涨。涨了就看日志里的 `update moved to dead letter`，里面有更新类型和错误原因；查清是哪段处理逻辑或哪种数据反复出错，再到 Telegram 看受影响的申请。死信默认保留 30 天。

## 9. 实例与 token

**同一个 token 只能跑一个实例。** 同一个 `data/` 上开第二个实例，会拿不到 `data/yabot.lock` 的锁，直接退出。在另一台机器（或者另一个目录）上用同一个 token 再跑一个，两边同时拉更新，Telegram 会返回 409，YaBot 遇到 409 就退出。但 Docker 会把它重新拉起来，两个实例就这样一直互相顶掉，只能手动停掉其中一个。迁机时先在旧机器上 `docker compose down`，再在新机器上启动。

## 10. 常见问题

- **getMe 返回 401 或 404**：401 是 token 不对，检查 `.env`；404 是 token 格式不对，或者 `telegram.api_server` 写错了（默认 `https://api.telegram.org`）。改完 `docker compose up -d`。
- **Turnstile 提示 hostname 不符**：widget 的域名、`http.public_base_url` 里的域名、`turnstile.hostname` 三处要一致，site key 和 secret 要来自同一个正式 widget。
- **打开页面是 502**：YaBot 没在跑（`docker compose ps`），或者反代转发不到 `127.0.0.1:8080`（见第 3 节第 1 条）。
- **恢复或重启后收不到申请**：`/healthz` 正常，但日志里一直是 `retry deleting Telegram webhook`，说明 ingress 还没开始拉取，检查到 Telegram 的网络。
- **Mini App 打不开**：检查 DNS、证书和 BotFather 里的 Main Mini App URL。直接访问 `https://yabot.example.com/s/`，打不开就看反代和 YaBot 的日志。
- **启动报数据库权限错误**：`data/` 和里面的文件要属于 65532（`chown -R 65532:65532 /opt/yabot/data`）。
- **bot 收不到入群申请，或者申请没有弹出验证页**：确认 Guard Mode 已开、群设置里已把这个 bot 指派为入群审核 bot、测试用的邀请链接需要审批、bot 是群管理员且有邀请用户和限制成员的权限、getMe 返回 `"supports_join_request_queries":true`、日志里没有 409。
