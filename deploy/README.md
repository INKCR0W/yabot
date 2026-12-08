# YaBot operations guide

[简体中文](README.zh-Hans.md)

Replace `yabot.example.com` with your own domain everywhere below.

## 1. Before going live

- [ ] Set up BotFather as described in section 2.
- [ ] Create a real Turnstile widget in Cloudflare with your domain as its hostname. `http.public_base_url`, `turnstile.hostname` and the widget must all use the same domain. Cloudflare's public test keys fail the backend's binding checks, so use the site key and secret of a real widget.
- [ ] Point DNS at the VPS and open inbound TCP 80 and 443. Caddy obtains and renews the certificate. If the domain is on Cloudflare, set this record to DNS only (grey cloud): with the proxy on, every client IP YaBot sees is a Cloudflare edge, and the per-IP rate limit lumps many users into one bucket. After installing, open `https://yabot.example.com/s/` and check that the page loads with a valid certificate.
- [ ] Set up off-host copies of the backups (section 6), check that daily snapshots actually arrive there, and do one restore drill on another machine (section 6).
- [ ] Put the maintainers' Telegram user IDs in `maintainer.user_ids`. Each maintainer must send `/start` to the bot in a private chat once, or the bot cannot message them. To use a status channel, make the bot a channel admin (with post and invite rights) first, then set the channel under "Service alerts" in the Mini App.
- [ ] Run only one instance per bot token, test machines included (section 8).

## 2. BotFather

- [ ] Turn on Guard Mode, Allow Groups and Group Privacy.
- [ ] Set the Main Mini App URL to `https://yabot.example.com/s/`.
- [ ] Set the default administrator rights to inviting users and restricting members (`invite_users`, `restrict_members`). YaBot also sets them on every start.
- [ ] Set the privacy policy link to `https://yabot.example.com/s/privacy`. The page is built in and states the default retention: 30 days for verification history and for data of chats the bot left or that migrated, 90 days for the settings audit, 7 days for backups. If you change `retention.*` or `store.backup_keep`, keep off-host backups longer than 7 days, or skip the 30-day log retention in section 3, the page is no longer accurate.
- [ ] Keep Inline, Secretary, Bot-to-Bot, Threaded, Guest and Bot Management off.
- [ ] Remove command menus left over from earlier use (below).

YaBot manages 4 command menus: `/start` in the `all_private_chats` scope and `/ban`, `/unban` in the `all_chat_administrators` scope, each in the default language (empty `language_code`) and `zh`. With `telegram.commands = true` it writes these 4; with `false` it deletes them.

YaBot leaves every other scope and language alone. If this token had menus set elsewhere before, delete them yourself with the scope and language they were set with. The script below prompts for the token without echoing it, so the token stays out of shell history and process arguments. Following the examples, write one line per leftover menu with its scope (`default`, `chat`, `chat_administrators`, `chat_member`, another language, and so on) and chat ID (plus the user ID for `chat_member`). Success prints `"ok":true`; a failure prints Telegram's reason.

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

## 3. Install

1. Build from the repository root, replacing `v1.2.3` with the version you deploy. `CGO_ENABLED=0` gives a static binary that does not depend on the VPS's glibc version. For an arm64 VPS, set `GOARCH=arm64`.

   ```sh
   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "-X main.version=v1.2.3" ./cmd/yabot
   ```

2. Copy the `yabot` binary and the `deploy/` directory to the VPS and run the following where they are. Creating the user is needed only once.

   ```sh
   sudo useradd --system --user-group --home-dir /var/lib/yabot --shell /usr/sbin/nologin yabot
   sudo install -d -o root -g yabot -m 0750 /etc/yabot
   sudo install -d -o yabot -g yabot -m 0700 /var/lib/yabot
   sudo install -o root -g root -m 0755 yabot /usr/local/bin/yabot
   sudo install -o root -g yabot -m 0640 deploy/config.example.toml /etc/yabot/config.toml
   sudo install -o root -g root -m 0600 deploy/yabot.env.example /etc/yabot/yabot.env
   openssl rand -base64 32
   sudoedit /etc/yabot/config.toml /etc/yabot/yabot.env
   ```

   In `config.toml`, set `http.public_base_url`, `turnstile.hostname`, `turnstile.site_key` and `maintainer.user_ids`. Secrets go in `yabot.env`: `YABOT_TELEGRAM_TOKEN`, `YABOT_TURNSTILE_SECRET`, and `YABOT_HMAC_KEY` (the string `openssl` printed above). Only root can read this file; systemd reads it and passes the values to the service. Keep a separate copy of the hmac key, since you need it when moving hosts or restoring.

3. Set up Caddy (assuming its systemd service is installed). If Caddy already serves other sites, skip the first command below, which would overwrite their configuration, and merge the site block from `deploy/Caddyfile` into the existing `/etc/caddy/Caddyfile` by hand. If the host runs only YaBot, use the bundled file:

   ```sh
   sudo install -o root -g root -m 0644 deploy/Caddyfile /etc/caddy/Caddyfile
   ```

   Then set the domain, check the configuration and start:

   ```sh
   sudoedit /etc/caddy/Caddyfile
   sudo caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile
   sudo systemctl enable --now caddy
   sudo systemctl reload caddy
   ```

4. Install the systemd unit and start YaBot.

   ```sh
   sudo install -o root -g root -m 0644 deploy/yabot.service /etc/systemd/system/yabot.service
   sudo systemctl daemon-reload
   sudo systemctl enable --now yabot
   ```

5. Logs carry user and chat IDs, and the data deletion features cannot remove them from journald. Limit journald retention to 30 days, which is what the privacy page states. This applies to every service on the machine:

   ```sh
   sudo install -d /etc/systemd/journald.conf.d
   printf '[Journal]\nMaxRetentionSec=30day\nMaxFileSec=1day\n' | sudo tee /etc/systemd/journald.conf.d/retention.conf
   sudo systemctl restart systemd-journald
   ```

   Systems with rsyslog (Ubuntu, for example) also write these logs to `/var/log/syslog`; make sure its logrotate cycle keeps them no longer than 30 days.

## 4. Start and stop

```sh
sudo systemctl start yabot
sudo systemctl stop yabot
sudo systemctl restart yabot
sudo journalctl -u yabot -b -n 100 --no-pager
sudo journalctl -u yabot -f
```

What the log shows on start:

- First `starting YaBot`, then `Telegram getMe succeeded`. If it says `"supports_join_request_queries":false`, YaBot warns and starts anyway; check that Guard Mode is on in BotFather.
- If getMe gets 401 or 404 (wrong token or wrong `telegram.api_server`), YaBot logs an error with the reason and exits; systemd keeps restarting it under the rules at the end of this section, so fix the config and run `sudo systemctl restart yabot`. Changes to `config.toml` or `yabot.env` take effect only after a restart. On temporary problems such as network errors, 5xx or 429 it logs `Telegram getMe failed; retrying` and tries again after a wait that starts at 1 second and doubles up to 1 minute, or longer if Telegram asks for a longer `retry_after`. It keeps waiting until getMe succeeds or the service is stopped, and does not exit.
- Next it opens the database, runs migrations, and starts admin, store, dispatcher, scheduler, authz, sender, the tenant services, guard, janitor, HTTP, ingress and `bot_setup` in that order, each with a `component start finished` line. Before polling, ingress deletes any webhook without dropping pending updates.
- `bot_setup` sets the command menus, the **Settings** button in private chats and the default administrator rights in the background, so the service handles join requests right away. A failed step logs `Telegram bot setting failed; will retry` with the step name and is retried automatically; when all are done it logs `Telegram bot settings applied`.

On stop (`systemctl stop` or `restart` sends SIGTERM), components stop in reverse order, each given up to 10 seconds, and the log ends with `YaBot stopped`. A restart never approves a request twice: committed state is restored from SQLite at start, and Telegram redelivers updates that were not yet confirmed. Any request older than the 9-second handling window by the time polling resumes, whether it was unfinished before the stop or arrived during it, is recorded as missed (`result="missed"`) and left for group admins to approve by hand; requests that already got their verification page are restored from the database and are not subject to this window.

If the process crashes, systemd restarts it: the first wait is 1 second and grows to 1 minute (systemd 254 and later; older versions always wait 1 second). When a start fails, use the `journalctl` commands above to find the first error of that run.

## 5. Upgrade and roll back

Keep the old binary, install the new one and restart. If the new version fails to start and you try again, skip the first line, or `yabot.previous` gets overwritten by the new version and you can no longer roll back.

```sh
sudo cp -p /usr/local/bin/yabot /usr/local/bin/yabot.previous
sudo install -o root -g root -m 0755 ./yabot /usr/local/bin/yabot
sudo systemctl restart yabot
sudo journalctl -u yabot -b -n 100 --no-pager
```

When the new version migrates the database (including the empty database of a first install), store takes a snapshot first and logs `store backup published` with its path. Snapshots are in `/var/lib/yabot/backup/`, named like `yabot-premigrate-YYYYMMDDThhmmss.sssZ-<12 hex digits>.db`. Each migrated component logs `store component migrated`. If a previous upgrade failed halfway and you retry, you may see `reusing store backup before migration`, meaning the earlier snapshot is reused.

To roll back, stop the service and put the old binary back with `sudo install -o root -g root -m 0755 /usr/local/bin/yabot.previous /usr/local/bin/yabot`. If the new version changed the database schema, the old binary refuses to start; restore that pre-migration snapshot as in section 6 first, losing whatever was written after it. If the schema did not change, start on the current database. Pre-migration snapshots are deleted by the daily backup once they are `store.backup_keep` days old (7 by default), and several upgrades in a short time keep only the latest `store.backup_keep` of them. Off-host copies are kept for 7 days too, so roll back within a week of the upgrade.

## 6. Backup and restore

YaBot takes a snapshot with `VACUUM INTO` once a day; janitor checks every hour whether a recent snapshot exists. Snapshots are in `/var/lib/yabot/backup/`, named by UTC time like `yabot-YYYYMMDDThhmmss.sssZ.db`. Success logs `store backup published`. On a `janitor task failed` line with `"task":"backup"`, read the error: either the snapshot was not made, or the new snapshot was written and only a later step (syncing the directory, deleting old snapshots) failed. Only a `store backup published` line confirms that a backup succeeded.

Local snapshots are rotated by count: `store.backup_keep` = 7 by default, which is 7 days in normal operation. While the service is down or backups keep failing, old snapshots stay longer.

### Off-host copies

Copy only the snapshots in the backup directory, never the live `yabot.db` and its `-wal` and `-shm` in the data directory. Off-host snapshots must also be deleted after 7 days to match what the privacy page says.

The example uses rclone: copy new snapshots, then delete remote ones older than 6 days (cleanup runs once a day, so the oldest copy never reaches 7 days). `backup-remote:yabot` is an example; use your own remote and path, written as `remote:bucket/prefix` for S3. Pick a remote that keeps file modification times and deletes without a recycle bin, such as SFTP to another machine (set `known_hosts_file` so the host key is checked) or S3-compatible storage without versioning; otherwise the 7 days count from upload time, or deleted files stay recoverable from the trash. For Google Drive, add `--drive-use-trash=false` to `rclone delete`. Only root and yabot can read the backup directory, so run it as root: set up the remote with `sudo rclone config` (the config lives under root), then create a script and run it once by hand to check that files arrive and nothing fails. cron's PATH is usually just `/usr/bin:/bin`; if rclone lives elsewhere, use its full path in the script (`command -v rclone` shows it).

```sh
sudo tee /usr/local/sbin/yabot-offsite-backup >/dev/null <<'EOF'
#!/bin/sh
rclone copy /var/lib/yabot/backup backup-remote:yabot --include 'yabot-*.db' --max-age 6d
copied=$?
rclone delete backup-remote:yabot --include 'yabot-*.db' --min-age 6d || exit 1
exit $copied
EOF
sudo chmod 0755 /usr/local/sbin/yabot-offsite-backup
sudo /usr/local/sbin/yabot-offsite-backup
```

Finally add a line with `sudo crontab -e` to run it daily at 4 am: `0 4 * * * /usr/local/sbin/yabot-offsite-backup`. Nobody tells you when cron fails, so check the date of the newest remote snapshot now and then.

### Restore

**Do not rehearse on the production machine**: the script below replaces the current database with an old snapshot, losing settings, lists and join request records written after it. Rehearse on another machine with its own subdomain: point DNS at it, use the subdomain as the site name in its Caddyfile, in `http.public_base_url` and in `turnstile.hostname`, and add it to the Turnstile widget's allowed hostnames. Install it as in section 3 with the token of a test bot set up as in section 2 in `yabot.env`; its Main Mini App URL also points at the subdomain. Do not use the production token, which would fight the live instance for updates (section 8). Then take a snapshot from your off-host copies, restore it with the steps below, and run a join request through the test bot (the test group must have that bot assigned as its join request guard). Delete that machine's data afterwards.

For a real restore, work in a maintenance window. Pick a snapshot compatible with the current binary and set `snapshot` below to its full path.

```sh
(
  set -eu
  snapshot=/var/lib/yabot/backup/yabot-20261208T020000.000Z.db
  state=/var/lib/yabot
  sudo test -s "$snapshot"
  sudo systemctl stop yabot
  saved=$(sudo mktemp -d "$state/restore-old.XXXXXXXX")
  for file in yabot.db yabot.db-wal yabot.db-shm; do
    if sudo test -e "$state/$file"; then
      sudo mv "$state/$file" "$saved/"
    fi
  done
  sudo install -o yabot -g yabot -m 0600 "$snapshot" "$state/yabot.db"
  sudo systemctl start yabot
)
```

Always move the old database together with its `-wal` and `-shm`. If you replace only `yabot.db`, the leftover WAL gets applied to the restored database.

After the start, check health; you should get HTTP 200 with `"healthy":true`:

```sh
curl -i http://127.0.0.1:9090/healthz
```

A healthy `/healthz` only means the process and database are fine, not that join requests are coming in. Finish by sending a join request to a test group from a second account and completing verification; the restore counts as done once it is approved. Once you are satisfied, delete the moved-out database (`/var/lib/yabot/restore-old.*`). It holds user data that no retention job cleans up, so it stays until you remove it.

A restore brings back data deleted after the snapshot. The service does not record who deleted what and cannot redo deletions on their behalf, so anyone who used "Delete my data" or "Delete group data" during that time has to do it again.

## 7. Signals to watch

There is no alerting system and the admin port listens only on localhost, so you check these yourself. Counters reset on every restart; to see growth, compare two readings from the same run.

```sh
curl -s http://127.0.0.1:9090/metrics |
  grep -E '^yabot_(store_(batch_aborts_total|wal_pages|wal_growing)|maintainer_alerts_total|clock_skew_seconds|sender_(gate_paused|requests_total)|guard_closed_total|ingress_(lag_seconds_|settle_seconds_|full_batch_ratio|dead_letters_total))'
sudo journalctl -u yabot -b -n 100 --no-pager
curl -i http://127.0.0.1:9090/healthz
```

**Store fault.** Should never happen. After 3 database write batches fail in a row, the log shows `store entered fault state`, the process exits with an error and systemd restarts it. Look at the preceding `store batch failed` lines, disk space, permissions and disk I/O, and whether `yabot_store_batch_aborts_total` is rising.

**Verification service outage.** This counts only errors of the verification service itself (for example Cloudflare being unreachable), not users who fail the check. It is evaluated only when a new verification result arrives: once a verifier has failed at least 3 times and at least 1 minute has passed since the first failure, maintainers get a message (when maintainer alerts are on); a failing result at least 5 minutes after the first failure sends one more to the status channel (if set), and both can be triggered by the same result. Before alerts start, a new failure more than 10 minutes after the first one starts the count over. The next successful verification sends a recovery message to everyone who got the outage message. Run a verification with the real widget and check the network from the VPS to Cloudflare. If alerts do not arrive, check the private chat and channel permissions, `yabot_maintainer_alerts_total`, and `maintainer alert not delivered` or `maintainer alert dropped` in the log.

**Clock skew.** `yabot_clock_skew_seconds` should stay within 2 seconds either way; beyond that the log shows `Telegram clock skew exceeds threshold`. Check NTP and sync the system clock.

**WAL keeps growing.** `yabot_store_wal_growing` is normally 0. It becomes 1, with `store WAL keeps growing` in the log, after the WAL page count has risen 20 times without dropping once (a flat sample neither counts nor resets; any drop starts over). Watch `yabot_store_wal_pages` and disk space, and look for sustained heavy writes, long read transactions or a backup in progress.

**Global 429 pause.** `yabot_sender_gate_paused{scope="global"}` is normally 0. It becomes 1 when Telegram asks to wait more than 30 seconds or all three groups of Telegram methods (join request handling, sending messages, everything else) are paused. Meanwhile `/healthz` returns 503 with `degraded: sender globally paused until …`. The service is still running and returns to 200 by itself when the pause ends, so do not restart it for this. If it keeps happening, watch `outcome="retry"` in `yabot_sender_requests_total` (429, 5xx and network errors all count there) and find a way to send fewer requests.

**Missed join requests.** `yabot_guard_closed_total{result="missed"}` has no fixed normal value; compare it with your usual level. If it jumps, check for a global pause, inbound lag and a raid, and look in Telegram for requests still waiting.

**Inbound lag.** The target for the corrected lag p99 is 3 seconds or less. `yabot_ingress_lag_seconds` is a histogram: take two readings some time apart, subtract the earlier count of each `vmrange` bucket from the later one, and add them up from the smallest bucket; the bucket where the running total reaches 99% of the new samples gives the rough p99 (with no new samples, wait for traffic). Above 3 seconds, check clock skew, network latency to Telegram, the full batch ratio and `yabot_ingress_settle_seconds`.

**Full batch ratio.** `yabot_ingress_full_batch_ratio` is the share of the last 100 successful polls (at most) that came back with a full 100 updates; compare it with your usual level. If it stays high there may be a backlog; read it together with inbound lag and batch settle time, then check the round trip to Telegram. The design target of 1,000 updates per second assumes an RTT to Telegram of at most 80 ms.

**Dead letters.** `yabot_ingress_dead_letters_total` should not grow. If it does, `update moved to dead letter` in the log gives the update kind and the error; find which handler or kind of data keeps failing, and check the affected requests in Telegram. Dead letters are kept for 30 days by default.

## 8. One instance per token

A second instance on the same data directory cannot take the lock on `/var/lib/yabot/yabot.lock` and exits. An instance on another machine (or another data directory) with the same token makes both poll at once; Telegram answers 409 and YaBot exits on 409. systemd restarts it under the rules in section 4, so the two keep knocking each other out until you stop one by hand.

When moving hosts, run `sudo systemctl disable --now yabot` on the old one before starting the new one.

## 9. Common problems

- **getMe returns 401 or 404**: 401 means a wrong token; check `/etc/yabot/yabot.env`. 404 means a malformed token or a wrong `telegram.api_server` (default `https://api.telegram.org`). Restart after fixing.
- **Turnstile reports a hostname mismatch**: the widget's domain, the domain in `http.public_base_url` and `turnstile.hostname` must match, and the site key and secret must come from the same real widget.
- **No join requests after a restore or restart**: if `/healthz` is fine but the log keeps showing `retry deleting Telegram webhook`, ingress has not started polling yet; check the network to Telegram.
- **The Mini App does not open**: check DNS, the certificate and the Main Mini App URL in BotFather. Open `https://yabot.example.com/s/` directly; if it fails, read the Caddy and YaBot logs.
- **The bot gets no join requests, or requests do not open the verification page**: check that Guard Mode is on, the group's settings assign this bot as its join request guard, the test invite link requires approval, the bot is a group admin with invite and restrict rights, getMe reports `"supports_join_request_queries":true`, and the log has no 409.
