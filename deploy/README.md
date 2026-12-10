# YaBot operations guide

[简体中文](README.zh-Hans.md)

YaBot ships as the Docker image `inkcrow/yabot`. On the server, one directory is one instance: config, secrets, database and backups all live in that directory, and the container only runs the program. The examples use `/opt/yabot`; replace `yabot.example.com` with your own domain everywhere.

## 1. Before going live

- [ ] Docker and the Compose plugin are installed (`docker compose version` prints a version).
- [ ] You have a web server that can do HTTPS reverse proxying, such as OpenResty in 1Panel, Nginx in aaPanel (BT), or a plain Nginx (section 3).
- [ ] BotFather is set up as in section 2.
- [ ] A production Turnstile widget exists in Cloudflare with your domain as its hostname. `http.public_base_url`, `turnstile.hostname` and the widget must use the same domain. Cloudflare's public test keys fail the backend's binding check, so use the site key and secret of a real widget.
- [ ] DNS points to the server, and inbound TCP 80 and 443 are open. If the domain is on Cloudflare, DNS only (grey cloud) is the simplest. To use the proxy (orange cloud), set up the real client IP as in section 3; otherwise every client IP YaBot sees is a Cloudflare node, and per-IP rate limiting lumps many users into one bucket. After installing, open `https://yabot.example.com/s/` and check that the page loads with a valid certificate.
- [ ] Off-site backup sync is set up (section 7): today's snapshot actually reached the other machine, and you have done one restore drill on another machine.
- [ ] Maintainer Telegram user IDs are in `maintainer.user_ids`. Each maintainer has to send the bot `/start` in a private chat once, or the bot cannot message them. To use a status channel, first make the bot a channel admin (post messages and invite users), then set the channel under "Fault alerts" in the Mini App.
- [ ] One bot token runs exactly one instance, test machines included (section 9).

## 2. BotFather

- [ ] Turn on Guard Mode, Allow Groups and Group Privacy.
- [ ] Set the Main Mini App URL to `https://yabot.example.com/s/`.
- [ ] Set default admin rights to invite users and restrict members (`invite_users`, `restrict_members`). YaBot also sets this on every start.
- [ ] Set the privacy policy link to `https://yabot.example.com/s/privacy`. The built-in page contains the full policy, including configurable retention defaults, how to delete personal and group data, and the limits on deletion for backups and service logs. Set log retention on the host as described in section 4. This guide recommends 30 days. If you enable off-site backups, follow this guide’s 7-day retention requirement. Raise privacy questions through [repository issues](https://github.com/INKCR0W/yabot/issues).
- [ ] Leave Inline, Secretary, Bot-to-Bot, Threaded, Guest and Bot Management off.
- [ ] Remove leftover command menus (below).

YaBot manages 4 command menus: `/start` in the `all_private_chats` scope, `/ban` and `/unban` in the `all_chat_administrators` scope, each in the default language (empty `language_code`) and `zh`. With `telegram.commands = true` it writes these 4; with `false` it deletes these 4.

Menus in other scopes and languages are not YaBot's business. If this token had menus set elsewhere before, delete them yourself with their original scope and language. The script below prompts for the token (input is hidden), so the token stays out of shell history and process arguments. Following the examples, write one line per leftover menu with its scope (`default`, `chat`, `chat_administrators`, `chat_member`, other languages and so on) and group ID (`chat_member` also needs the user ID). Success prints `"ok":true`; failure prints Telegram's reason.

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

## 3. Reverse proxy and HTTPS

YaBot listens only on `127.0.0.1:8080`. Your web server handles HTTPS and forwards to it. Any web server works as long as it meets four conditions:

1. **It runs on the same machine and forwards to `http://127.0.0.1:8080`.** YaBot only trusts proxy headers that come from 127.0.0.1. If your panel runs Nginx in a container that does not use the host network, its 127.0.0.1 is the container itself and you get 502 forever.
2. **It appends the client IP to `X-Forwarded-For`.** YaBot takes the rightmost value of this header as the client IP for rate limiting. Set it explicitly: if you don't, Nginx passes the client's own header through unchanged and the IP can be forged.
3. **It serves HTTPS to the outside.** Telegram only opens Mini Apps over https.
4. **Its access log leaves out the request target and the referrer.** Private verification links carry a `?t=` ticket. A default access log (Nginx's `combined` format, for example) stores it with the full request line, and older or third-party pages may also send it in `Referer`. Use a log format for this site without `$request` and `$http_referer` (log `$uri` for the path) or turn the access log off.

Plain Nginx:

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    access_log off;   # request lines can carry a ?t= ticket
}
```

Don't add gzip or rewrite `Content-Security-Policy`; YaBot handles compression and security headers itself.

- **1Panel**: Websites → Create website → Reverse proxy. Use your domain as the primary domain and `http://127.0.0.1:8080` as the proxy address. Then request a certificate and turn on HTTPS in the site's HTTPS settings.
- **aaPanel (BT)**: Website → Add site (enter the domain, no database or FTP), then add an entry under the site's "Reverse proxy" with target URL `http://127.0.0.1:8080`. Under "SSL", request a Let's Encrypt certificate and force HTTPS.

Afterwards open the config the panel generated and check that the `X-Forwarded-For` line is there (either `$proxy_add_x_forwarded_for` or `$remote_addr` is fine).

### With the Cloudflare proxy (orange cloud)

With the proxy on, the server is reached by Cloudflare nodes, so Nginx has to restore the client IP from `CF-Connecting-IP` first. Add all of Cloudflare's IP ranges in the site's server block (go by https://www.cloudflare.com/ips/ and follow it when it changes), and set the proxy's `X-Forwarded-For` to `$remote_addr`:

```nginx
set_real_ip_from 173.245.48.0/20;   # one line per Cloudflare range, IPv4 and IPv6
set_real_ip_from 2400:cb00::/32;
real_ip_header CF-Connecting-IP;

location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $remote_addr;
    proxy_set_header X-Forwarded-Proto $scheme;
    access_log off;   # request lines can carry a ?t= ticket
}
```

Because only Cloudflare's ranges are trusted, someone connecting to the server directly can't forge the header. Ideally also restrict ports 80 and 443 to those ranges in the firewall. For the certificate you can use a Cloudflare origin certificate (the private key is shown only once, at creation, so save it then) with SSL/TLS mode set to Full (strict), or have the panel get a Let's Encrypt certificate through DNS validation with a Cloudflare API token.

## 4. First deployment

Run as root on the server (`sudo -i`). `ref` picks the branch or tag the files come from, and `tag` the image; they must match. The default pair is the main branch with the `edge` image (no release has been published yet). Once releases exist, use a release tag with its image, for example `ref=v1.2.3 tag=1.2.3`. The block stops at the first failed step and does nothing if `.env` already exists:

```sh
install -d -m 0750 /opt/yabot
cd /opt/yabot
(
  set -e
  test ! -e .env
  ref=main tag=edge   # for a release: ref=v1.2.3 tag=1.2.3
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

`data/` must belong to 65532, the non-root user YaBot runs as inside the image. The block sets `image` in `docker-compose.yml` to `inkcrow/yabot:$tag`, replacing the file's default `latest` (the newest release). Don't pair files and images from different versions: YaBot rejects config keys it doesn't know, so a `main` config on a release image (or a release config on a much newer image that changed keys) fails validation at startup.

Then edit two files (`nano .env`, `nano config.toml`):

- `.env`: `YABOT_TELEGRAM_TOKEN`, `YABOT_TURNSTILE_SECRET`, and `YABOT_HMAC_KEY` (the string `openssl` printed above; keep a copy somewhere else, you need it to move or restore). Log times follow the host time zone; to use another one, add a line such as `TZ=Asia/Shanghai` to `.env`.
- `config.toml`: `http.public_base_url`, `turnstile.hostname`, `turnstile.site_key`, `maintainer.user_ids`.

Start it one of two ways:

- **In 1Panel**: Containers → Compose → Create → choose by path, and pick `/opt/yabot/docker-compose.yml`. From then on you can start, stop and read logs in 1Panel.
- **On the command line**: run `docker compose up -d` in `/opt/yabot`.

Manage each instance one way only. If both start a container, the later one can't get the data directory lock and keeps restarting.

Finally, set log retention on the host. Logs carry `user_id` and `chat_id` and are cleared according to the host’s retention settings. The commands below apply this guide’s recommended 30-day retention to every service on the machine.

```sh
install -d /etc/systemd/journald.conf.d
printf '[Journal]\nMaxRetentionSec=30day\nMaxFileSec=1day\n' > /etc/systemd/journald.conf.d/retention.conf
systemctl restart systemd-journald
```

On systems with rsyslog (Ubuntu, for example) the same logs also go to `/var/log/syslog`; make sure its logrotate cycle is 30 days or shorter.

## 5. Start, stop and logs

Run these in `/opt/yabot` (or use the matching buttons on the 1Panel compose page):

```sh
docker compose up -d                   # start; also after editing .env or docker-compose.yml
docker compose restart                 # restart; after editing config.toml
docker compose stop                    # stop
docker compose logs --tail=100 -f      # logs
curl -i http://127.0.0.1:9090/healthz  # health
```

A `config.toml` change takes effect on `restart` as long as the file is edited in place (with `nano`, for example); if your editor replaces the file (`sed -i`, some panel editors), use `docker compose up -d --force-recreate`. `.env` is read only when the container is created, so after changing it run `up -d`.

What startup looks like in the log:

- First `starting YaBot`, then `Telegram getMe succeeded`. If it contains `"supports_join_request_queries":false`, YaBot warns and starts anyway; check Guard Mode in BotFather.
- If getMe gets 401 or 404 (wrong token, or wrong `telegram.api_server`), YaBot logs one error with the reason and exits, and Docker keeps restarting it. Fix the config and run `up -d`. On temporary problems such as network errors, 5xx or 429, it logs `Telegram getMe failed; retrying` and waits before trying again: 1 second at first, doubling up to 1 minute, or longer if Telegram sends a longer `retry_after`. It keeps going until it succeeds or is stopped, and does not exit.
- Next it opens the database, runs migrations, and starts admin, store, dispatcher, scheduler, authz, sender, the tenant services, guard, janitor, HTTP, ingress and `bot_setup` in that order, each with a `component start finished` line. Before polling, ingress deletes any existing webhook without dropping pending updates.
- `bot_setup` sets the command menus, the **Settings** button at the bottom left of private chats and the default admin rights in the background, so it doesn't hold up join requests. A failed step logs `Telegram bot setting failed; will retry` naming the step, and is retried automatically; when everything is set it logs `Telegram bot settings applied`.

On stop, components stop in reverse order, each given up to 10 seconds, and the last line is `YaBot stopped`; compose allows 170 seconds. A restart doesn't approve anything twice: committed state is reloaded from SQLite, and Telegram redelivers updates that weren't acknowledged. But any request, whether left unfinished before the stop or arriving while YaBot was down, that is already past its handling window when polling resumes (9 seconds for requests Telegram hands to YaBot; about 4.5 minutes for requests verified in private chat) is recorded as missed (`result="missed"`) and left for group admins to approve by hand. Requests that already showed the verification page or got a private message are restored from the database and are not subject to that window, and decisions already made for private-chat requests are still sent. For a request Telegram handed to YaBot, a decision made before the verification page was shown that was saved but not yet sent before the stop is also recorded as missed once those 9 seconds have passed; a decision made after the verification page was shown is sent as usual after the restart.

If the process crashes or exits with an error, Docker brings it back: the delay starts at 0.1 seconds and doubles up to 1 minute. When startup fails, use `docker compose logs` to find the first error of that run.

## 6. Upgrade and rollback

`docker-compose.yml` uses `inkcrow/yabot:latest` (the latest release) by default; the first-deployment steps replace it with the tag you chose. You can pin a version instead, such as `inkcrow/yabot:1.2.3`; `edge` is the latest build of the main branch. To upgrade:

```sh
docker compose pull
docker compose up -d
docker compose logs --tail=100 -f
```

When a new version migrates the database (an empty database on first deployment counts too), store takes a snapshot first. The log shows `store backup published` with the file path; the snapshot is in `data/backup/`, named like `yabot-premigrate-YYYYMMDDThhmmss.sssZ-<12 hex digits>.db`. Each migrated component logs `store component migrated`. If a previous upgrade failed halfway and you retry, you may see `reusing store backup before migration`, meaning the earlier snapshot is reused.

To roll back, change `image` in `docker-compose.yml` to the old version and run `docker compose pull && docker compose up -d`. If the new version changed the database schema, the old version refuses to start, logging `store migration component … binary knows version …`. In that case set `image` and `pull` first, then run the restore script in section 7 with that pre-migration snapshot (`data/backup/yabot-premigrate-*.db`); the script's final `up -d` starts the old version. Don't reverse the order: if you restore first and change the version afterwards, the new version migrates the snapshot again. Data written after the snapshot is lost. If the schema didn't change, just start on the current database. Pre-migration snapshots are deleted by the daily backup once they are `store.backup_keep` days old (default 7); after several upgrades in a short time, only the latest `store.backup_keep` migration snapshots are kept. If you need to roll back, check promptly that a usable pre-migration snapshot is still available locally or off-site.

Before upgrading, compare your `config.toml` with the new `config.example.toml`. For the version that no longer limits all outgoing calls to 25 per second, replace the whole `[sender]` section with the new example: the new version removes `global_rps` and `global_burst` and adds `message_rps`, `message_burst` and `message_workers`, so an old config that still has `global_rps` or `global_burst` fails to start with `unknown TOML keys`; keeping old quotas such as `workers = 16` with the new defaults for the rest also fails the quota checks at startup, and the log names the key. When rolling back, restore the old `[sender]` section too: older versions don't know `message_rps`, `message_burst` or `message_workers`, so remove them or put back your original `[sender]` section. The same version raises the default `max_inflight` under `[http]` from 256 to 2048; if your config copied `max_inflight = 256` from the old example, change it to 2048 or delete the line to use the default.

Newer versions also check two values at startup: `retention.guard_history` must be between 24h and 720h, and `turnstile.timeout` must be at most 8s. An old config outside these ranges fails to start, and the log names the key (`must be between 24h and 720h`, `must be <= 8s`).

From the version that caps the WAL at 64 MB, the metric `yabot_store_wal_growing` is renamed to `yabot_store_wal_over_limit` and now means the WAL stays over that limit (see section 8). Update local checks or alerts that match the old name.

## 7. Backup and restore

YaBot takes a snapshot with `VACUUM INTO` once a day, and janitor checks every hour whether there is a recent one. Snapshots are in `/opt/yabot/data/backup/`, named by UTC time like `yabot-YYYYMMDDThhmmss.sssZ.db`. Success logs `store backup published`. If you see `janitor task failed` with `"task":"backup"`, read the error: the snapshot may have failed, or a new snapshot was written but a later step (syncing the directory, deleting old snapshots) failed. A backup is only confirmed when you see `store backup published`.

Local daily snapshots rotate by count. The default `store.backup_keep` is 7 snapshots, covering about 7 days in normal operation. If the service is down or backups keep failing, old snapshots stay longer.

### Off-site sync

Sync only the snapshots in the backup directory, never the live `data/yabot.db` and its `-wal` and `-shm`. Off-site snapshots must also be deleted after 7 days to match the privacy page.

Each day, the example rclone script copies new snapshots and then deletes remote snapshots older than 6 days. `backup-remote:yabot` is an example; use your own remote and path, and for S3 write `remote:bucket/prefix`. Pick a remote that keeps file modification times and deletes without a recycle bin, such as SFTP to another machine (set `known_hosts_file` when configuring, so the host key is checked) or S3-compatible storage without versioning. Otherwise cleanup may measure snapshot age from the upload time, or deleted files can still be recovered from the bin. For Google Drive, add `--drive-use-trash=false` to `rclone delete`. The backup directory is readable only by root, so run as root: configure the remote with `rclone config`, create the script, run it once by hand, and check that files arrive on the remote without errors. The PATH in cron is usually just `/usr/bin:/bin`; if rclone lives elsewhere, use its full path in the script (`command -v rclone` shows it).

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

Then add a line with `crontab -e` to run it at 4 a.m. daily: `0 4 * * * /usr/local/sbin/yabot-offsite-backup`. Nobody tells you when cron fails, so regularly check the dates of the newest and oldest remote snapshots.

### Restore

**Don't drill on the production machine**: the script below replaces the current database with an old snapshot, and settings, lists and request records written after the snapshot are lost. Drill on another machine with its own subdomain: DNS points to the drill machine, and its proxy site, `http.public_base_url` and `turnstile.hostname` all use that subdomain, which is also added to the Turnstile widget's allowed hostnames. Install it as in sections 3 and 4, and put the token of a test bot set up as in section 2 in `.env`, with that bot's Main Mini App URL also on the subdomain. Never use the production token, or the two instances fight over updates (section 9). Then take a snapshot from the off-site backup, restore it with the steps below, and go through a join request with the test bot (the test group must assign the test bot as its join request guard). Delete the data on that machine when you're done.

For a real restore, run as root during a maintenance window. Pick a snapshot compatible with the current image version and put its full path in `snapshot`:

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

Always move the old database out together with `-wal` and `-shm`. If you only replace `yabot.db`, the leftover WAL gets applied to the restored database.

After startup, check health; you want HTTP 200 and `"healthy":true`:

```sh
curl -i http://127.0.0.1:9090/healthz
```

A healthy `/healthz` only means the process and database are fine, not that join requests are coming in. Finish by sending a join request from a spare account in a test group and completing verification; the restore counts as successful only when it is approved. Once you're sure, delete the old database you moved out (`/opt/yabot/restore-old.*`). It contains user data, isn't covered by retention cleanup, and stays forever if left there.

Restoring a database snapshot for disaster recovery or version rollback brings back data deleted after the snapshot was taken. Users who deleted personal data after the snapshot need to select “Delete my data” again. If the restore brings back deleted group data and YaBot is already out of the group, YaBot removes the group from the management interface once it confirms it has left. A background task normally clears the group’s data according to the retention period for groups YaBot has left (30 days by default). If the restore brings back deleted group data and YaBot is currently in the group (for example, it was added back after deletion), that data is retained under normal use, and the group owner needs to select “Delete group data” again.

## 8. Signals to watch

There is no alerting system and the admin port is local only, so you have to log in and look. Counters reset on every restart; to see growth, compare two readings from the same run.

Capacity (load test on a 2-core, 2 GB container with a simulated Telegram round trip of 30±20 ms): YaBot sustains about 1500 join requests per second that Telegram hands to it (if applicants don't verify, sessions take 5 minutes to time out by default, so at that rate active sessions reach `max_active_total` after about a minute and new requests are recorded as missed). Under overload it estimates the queue wait from the recent average call time and the free workers, and new requests that would not make it are recorded as missed (`result="missed"`) and left for admins, so accepted requests can still finish within their window; an accepted request can still expire. YaBot limits private messages, group messages and admin actions such as bans, unbans and message deletions to `message_rps` in total (30 per second by default, matching Telegram's published message limit; Telegram doesn't say whether admin actions count toward it, so YaBot assumes they do). Each request verified in private chat needs one private message, so under sustained load private-chat verification stays under about 30 per second, and less when other messages go out at the same time; requests that don't get a slot are recorded as missed when their window ends. Bulk actions by an owner also queue up. Button answers are not limited by it. When many groups ban by command at once, removing the member and the command reply each wait up to about a minute, and whatever doesn't get a slot by then is not sent.

```sh
curl -s http://127.0.0.1:9090/metrics |
  grep -E '^yabot_(store_(batch_aborts_total|wal_pages|wal_over_limit)|maintainer_alerts_total|clock_skew_seconds|sender_(gate_paused|requests_total)|guard_closed_total|ingress_(lag_seconds_|settle_seconds_|full_batch_ratio|dead_letters_total))'
docker compose logs --tail=100
curl -i http://127.0.0.1:9090/healthz
```

**Store fault.** Should never happen. After 3 failed write batches in a row YaBot logs `store entered fault state` and exits with an error, and Docker restarts it. Look at the preceding `store batch failed` lines, disk space, the owner and mode of `data/`, disk I/O, and whether `yabot_store_batch_aborts_total` is growing.

**Verifier fault.** This counts only errors of the verification service itself (Cloudflare unreachable, for example), not users who fail. It is evaluated only when a new verification result arrives: once a verifier kind has at least 3 errors in total and 1 minute has passed since the first, maintainers get a message (if maintainer alerts are on); once an error result arrives 5 minutes after the first error, a message also goes to the status channel (if set). Both can be triggered by the same result. Before the alert condition is met, a new error more than 10 minutes after the first starts a new count. On the next successful verification, everyone who got the fault message gets a recovery message. Run a verification with the real widget and check the network from the server to Cloudflare. If alerts don't arrive, check private chat and channel permissions, `yabot_maintainer_alerts_total`, and `maintainer alert not delivered` or `maintainer alert dropped` in the log.

**Clock skew.** `yabot_clock_skew_seconds` should stay within 2 seconds either way; beyond that YaBot logs `Telegram clock skew exceeds threshold`. Check NTP and sync the system clock.

**WAL over its size limit.** `yabot_store_wal_over_limit` is normally 0. Under sustained writes YaBot restarts the WAL from its beginning once it passes 16384 pages (64 MB); a successful restart only shows in `yabot_store_wal_pages` after the next write. The flag becomes 1, with `store WAL stays over its size limit` in the log, when 20 checkpoint reports in a row are over the limit. This usually means a long read transaction is pinning an old snapshot, so the restart can't go through. Under sustained, saturated writes it can also turn on briefly, because the restart gives up while a write is in progress; it clears by itself. One report at or under the limit sets it back to 0 and logs `store WAL back within its size limit`. Look for long read transactions and watch disk space.

**Global 429 pause.** `yabot_sender_gate_paused{scope="global"}` is normally 0. It becomes 1 when Telegram asks for a wait longer than 30 seconds, or when join request approval, sending messages and other methods are all paused. During that time `/healthz` returns 503 with `degraded: sender globally paused until …`. The service is actually still running and returns to 200 by itself when the pause ends, so don't restart for this. If it keeps happening, watch `outcome="retry"` in `yabot_sender_requests_total` (429, 5xx and network errors all count there) and find ways to send fewer requests.

**Missed join requests.** `yabot_guard_closed_total{result="missed"}` has no fixed normal value; compare with your usual level. On a sudden jump, check for a global pause, ingress lag or a raid, and look in Telegram for pending requests.

**Ingress lag.** The target is a corrected-lag p99 under 3 seconds. `yabot_ingress_lag_seconds` is a histogram: take two readings some time apart, subtract the earlier count from the later one for each `vmrange` bucket, and add them up from smallest to largest; the bucket where the running total reaches 99% of the new samples is roughly the p99 (with no new samples, wait for traffic). Above 3 seconds, check clock skew, network latency to Telegram, the full batch ratio and `yabot_ingress_settle_seconds`.

**Full batch ratio.** `yabot_ingress_full_batch_ratio` is the share of the last 100 (at most) successful polls that returned a full batch of 100 updates. Compare it with your usual level and check `yabot_ingress_settle_seconds` alongside it. Ingress throughput depends on the server’s round-trip time (RTT) to `api.telegram.org`. Long polling fetches one batch at a time, with up to 100 updates per batch, so longer round trips mean fewer updates fetched per second. Run `ping -c 4 api.telegram.org` on the deployment server to measure RTT. If ping fails, run `curl -o /dev/null -s -w '%{time_connect}\n' https://api.telegram.org` to measure TCP connection time in seconds. Consider moving the instance to a data center closer to Telegram, for example in Europe, only if the full batch ratio and corrected ingress lag p99 both stay high and `yabot_ingress_settle_seconds` is much lower than RTT (network round trips are the bottleneck). The design target of 1000 updates per second assumes an RTT to Telegram of at most 80 ms.

**Dead letters.** `yabot_ingress_dead_letters_total` normally doesn't grow. If it does, read `update moved to dead letter` in the log, which has the update type and error; find which handler or which data keeps failing, and check the affected requests in Telegram. Dead letters are kept for 30 days by default.

**Dropped commands.** `yabot_commands_total{outcome="dropped"}` counts commands that got no reply. One group's commands run one at a time; when a burst in one group exceeds the queue for that group (`dispatch.mailbox_per_entity`, 16 by default), the extra commands are dropped without a reply. This is intended. Occasional growth is normal; steady growth for many groups points to overload, so check the signals above.

## 9. Instances and tokens

**One token, one instance.** A second instance on the same `data/` can't get the lock on `data/yabot.lock` and exits. With the same token on another machine (or another directory), both poll for updates, Telegram returns 409, and YaBot exits on 409. But Docker starts it again, so the two instances keep knocking each other out until you stop one by hand. When moving to another machine, run `docker compose down` on the old one first, then start the new one.

**Several bots on one machine.** One directory and one token per bot. Compose tells instances apart by directory name, so names must be unique (`/opt/a/yabot` and `/opt/b/yabot` count as the same one). Go through section 4 again for another directory (for example `/opt/yabot2`), including creating `data/` owned by 65532; otherwise Docker creates an empty root-owned directory that YaBot can't write to. Then set `http.listen` and `admin.listen` in its `config.toml` to another pair of free local ports (for example `127.0.0.1:8081` and `127.0.0.1:9091`), and create a new website in the panel that proxies to the new HTTP port. Leave `store.dir` in the container as it is. The performance target assumes 1 core and 1 GB per instance, so size the machine accordingly.

## 10. Troubleshooting

- **getMe returns 401 or 404**: 401 means the token is wrong; check `.env`. 404 means the token is malformed or `telegram.api_server` is wrong (default `https://api.telegram.org`). Run `docker compose up -d` after fixing.
- **Turnstile reports a hostname mismatch**: the widget's domain, the domain in `http.public_base_url` and `turnstile.hostname` must match, and the site key and secret must come from the same real widget.
- **The page shows 502**: YaBot isn't running (`docker compose ps`), or the proxy can't reach `127.0.0.1:8080` (section 3, item 1).
- **No join requests after a restore or restart**: `/healthz` is fine but the log keeps saying `retry deleting Telegram webhook`, so ingress hasn't started polling; check the network to Telegram.
- **The Mini App won't open**: check DNS, the certificate and the Main Mini App URL in BotFather. Open `https://yabot.example.com/s/` directly; if that fails, look at the proxy and YaBot logs.
- **Database permission errors on startup**: `data/` and everything in it must belong to 65532 (`chown -R 65532:65532 /opt/yabot/data`).
- **The bot gets no join requests, or requests don't show the verification page**: check that Guard Mode is on, the group has assigned this bot as its join request guard, the test invite link requires approval, the bot is a group admin with invite users and restrict members rights, getMe returns `"supports_join_request_queries":true`, and there is no 409 in the log.

## 11. Publishing the image

GitHub Actions builds the image (`.github/workflows/ci.yml`): checks run first, and only then is the image pushed to Docker Hub. A push to `main` publishes `edge`; a tag like `v1.2.3` publishes `1.2.3`, `1.2` and `latest`. Set `DOCKERHUB_USERNAME` and `DOCKERHUB_TOKEN` under Settings → Secrets and variables → Actions in the repository.

To release:

```sh
git tag -a v1.2.3 -m "Release v1.2.3"
git push origin v1.2.3
```

To publish by hand, run this from the repository root:

```sh
docker buildx create --use   # once, before the first manual release; needed for multi-arch builds
docker login -u inkcrow
docker buildx build -f deploy/Dockerfile \
  --platform linux/amd64,linux/arm64 \
  --provenance=false \
  --build-arg VERSION=v1.2.3 \
  -t inkcrow/yabot:1.2.3 -t inkcrow/yabot:1.2 -t inkcrow/yabot:latest \
  --push .
```
