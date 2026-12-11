# YaBot operations guide

[简体中文](README.zh-Hans.md)

YaBot ships as the Docker image `inkcrow/yabot`. On the server, one directory is one instance: config, secrets, database and backups all live there, and the container only runs the program. The examples use `/opt/yabot`; replace `yabot.example.com` with your own domain everywhere.

## 1. Before going live

- [ ] Docker and the Compose plugin are installed (`docker compose version` prints a version).
- [ ] You have a web server that can do HTTPS reverse proxying, such as OpenResty in 1Panel, Nginx in aaPanel (BT), or a plain Nginx (section 3).
- [ ] BotFather is set up as in section 2.
- [ ] A production Turnstile widget exists in Cloudflare with your domain as its hostname. `http.public_base_url`, `turnstile.hostname` and the widget must use the same domain. Cloudflare's public test keys fail the backend's binding check, so use the site key and secret of a real widget.
- [ ] DNS points to the server, and inbound TCP 80 and 443 are open. If the domain is on Cloudflare, DNS only (grey cloud) is the simplest. To use the proxy (orange cloud), set up the real client IP as in section 3; otherwise every client IP YaBot sees is a Cloudflare node, and per-IP rate limiting lumps many users into one bucket. After installing, open `https://yabot.example.com/s/` and check that the page loads with a valid certificate.
- [ ] Off-site backup sync is set up (section 7): the daily snapshots actually reach the other machine, and you have done one restore drill on another machine.
- [ ] Maintainer Telegram user IDs are in `maintainer.user_ids`. Each maintainer has to send the bot `/start` in a private chat once, or the bot cannot message them. To use a status channel, first make the bot a channel admin (post messages and invite users), then set the channel under "Service alerts" in the Mini App.
- [ ] One bot token runs exactly one instance, test machines included (section 9).

## 2. BotFather

- [ ] Turn on Guard Mode, Allow Groups and Group Privacy.
- [ ] Set the Main Mini App URL to `https://yabot.example.com/s/`.
- [ ] Set default admin rights to invite users and restrict members (`invite_users`, `restrict_members`). YaBot also sets this on every start.
- [ ] Set the privacy policy link to `https://yabot.example.com/s/privacy`. That built-in page is the full policy: the configurable retention defaults, how to delete personal and group data, and the limits on deletion for backup restores and service logs. The operator sets log retention on the host (section 4); this guide recommends 30 days. If you enable off-site backups, keep them for 7 days as this guide requires. Raise privacy questions through [repository issues](https://github.com/INKCR0W/yabot/issues).
- [ ] Leave Inline, Secretary, Bot-to-Bot, Threaded, Guest and Bot Management off.
- [ ] Remove leftover command menus (below).

YaBot manages 4 command menus: `/start` in the `all_private_chats` scope, `/ban` and `/unban` in the `all_chat_administrators` scope, each in the default language (empty `language_code`) and `zh`. With `telegram.commands = true` it writes these 4; with `false` it deletes these 4.

YaBot leaves menus in other scopes and languages alone. If this token had menus set elsewhere before, delete them yourself with their original scope and language. The script below prompts for the token (input is hidden), so the token stays out of shell history and process arguments. Write one line per leftover menu, following the examples, with its scope (`default`, `chat`, `chat_administrators`, `chat_member`, other languages and so on) and group ID; `chat_member` also needs the user ID. Success prints `"ok":true`; failure prints Telegram's reason.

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
4. **Its access log leaves out the request target and the referrer.** Private verification links carry a `?t=` ticket. A default access log (Nginx's `combined` format, for example) stores it with the full request line, and older or third-party pages may also send it in `Referer`. Use a log format for this site without `$request` and `$http_referer` (log `$uri` for the path), or turn the access log off.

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

`data/` must belong to 65532, the non-root user YaBot runs as inside the image. The block changes `image` in `docker-compose.yml` from the default `latest` (the newest release) to `inkcrow/yabot:$tag`. Keep files and image on the same version: YaBot rejects config keys it doesn't know at startup, so a `main` config on a release image, or an older release config on a newer image that changed keys, won't start.

Then edit two files (`nano .env`, `nano config.toml`):

- `.env`: `YABOT_TELEGRAM_TOKEN`, `YABOT_TURNSTILE_SECRET`, and `YABOT_HMAC_KEY` (the string `openssl` printed above; keep a copy somewhere else, you need it to move or restore). Log times follow the host time zone; to use another one, add a line such as `TZ=Asia/Shanghai` to `.env`.
- `config.toml`: `http.public_base_url`, `turnstile.hostname`, `turnstile.site_key`, `maintainer.user_ids`.

Start it one of two ways:

- **In 1Panel**: Containers → Compose → Create → choose by path, and pick `/opt/yabot/docker-compose.yml`. From then on you can start, stop and read logs in 1Panel.
- **On the command line**: run `docker compose up -d` in `/opt/yabot`.

Manage each instance one way only. If both start a container, the later one can't get the data directory lock and keeps restarting.

Finally, set log retention on the host. Logs carry `user_id` and `chat_id` and are cleared according to the host's retention settings. The commands below set this guide's recommended 30 days, for every service on the machine.

```sh
install -d /etc/systemd/journald.conf.d
printf '[Journal]\nMaxRetentionSec=30day\nMaxFileSec=1day\n' > /etc/systemd/journald.conf.d/retention.conf
systemctl restart systemd-journald
```

On systems with rsyslog (Ubuntu, for example) the same logs also go to `/var/log/syslog`, so its logrotate cycle must be 30 days or shorter too.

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

A restart doesn't approve anything twice. If YaBot is down for too long, requests past their handling window are recorded as missed and left for group admins to approve by hand. When startup fails, use `docker compose logs` to find the first error of that run.

## 6. Upgrade and rollback

`docker-compose.yml` uses `inkcrow/yabot:latest` (the latest release) by default; the first-deployment steps replace it with the tag you chose. You can pin a version instead, such as `inkcrow/yabot:1.2.3`; `edge` is the latest build of the main branch. Before upgrading, note the digest of the image that is running (look it up from the container, not the tag: if an earlier `pull` succeeded without an `up`, the tag already points at the new image), then back up `config.toml`; you need both to roll back. Make the backup before you compare your config with the new `config.example.toml` and change it:

```sh
docker image inspect --format '{{index .RepoDigests 0}}' "$(docker inspect --format '{{.Image}}' "$(docker compose ps -q yabot)")"
cp config.toml config.toml.bak
```

After the backup, update `config.toml` against the new example, then upgrade:

```sh
docker compose pull
docker compose up -d
docker compose logs --tail=100 -f
```

When a new version migrates the database (an empty database on first deployment counts too), store takes a snapshot first. The log shows `store backup published` with the file path; the snapshot is in `data/backup/`, named like `yabot-premigrate-YYYYMMDDThhmmss.sssZ-<12 hex digits>.db`. Each migrated component logs `store component migrated`. If a previous upgrade failed halfway and you retry, you may see `reusing store backup before migration`, meaning the earlier snapshot is reused.

To roll back, change `image` in `docker-compose.yml` to the digest you noted before upgrading (like `inkcrow/yabot@sha256:…`; for a release, the old version number also works), put `config.toml.bak` back as `config.toml` (if you changed the config to match the new example, the old image doesn't know the new keys and fails with `unknown TOML keys`), and run `docker compose pull && docker compose up -d`. If the schema didn't change, the old version just starts on the current database. If the new version changed the database schema, the old version refuses to start, logging `store migration component … binary knows version …`. In that case set `image` and `pull` first, then run the restore script in section 7 with that pre-migration snapshot (`data/backup/yabot-premigrate-*.db`); the script's final `up -d` starts the old version. Don't reverse the order: if you restore first and change the version afterwards, the new version migrates the snapshot again. Data written after the snapshot is lost.

Pre-migration snapshots are deleted by the daily backup once they are `store.backup_keep` days old (default 7); after several upgrades in a short time, only the latest `store.backup_keep` of them are kept. If you need to roll back, check soon that a usable pre-migration snapshot is still there, locally or off-site.

## 7. Backup and restore

YaBot takes a snapshot with `VACUUM INTO` once a day, and janitor checks every hour whether there is a recent one. Snapshots are in `/opt/yabot/data/backup/`, named by UTC time like `yabot-YYYYMMDDThhmmss.sssZ.db`. `store backup published` means the new snapshot is written. If the same run also logs `janitor task failed` with `"task":"backup"`, a later step such as deleting old snapshots failed, and the new snapshot can still be used to restore. If you see only that failure and no `store backup published`, the snapshot wasn't confirmed as published; check the error.

Local snapshots rotate by count. The default `store.backup_keep` is 7 snapshots, about 7 days in normal operation. If the service is down or backups keep failing, old snapshots stay longer.

### Off-site sync

Sync only the snapshots in the backup directory, never the live `data/yabot.db` and its `-wal` and `-shm`. Off-site snapshots must also be deleted after 7 days to match the privacy page.

Each day, the rclone script below copies new snapshots and then deletes remote snapshots older than 6 days. `backup-remote:yabot` is an example; use your own remote and path, and for S3 write `remote:bucket/prefix`. The remote must keep file modification times and delete without a recycle bin, such as SFTP to another machine (set `known_hosts_file` when configuring, so the host key is checked) or S3-compatible storage without versioning. Otherwise cleanup may measure snapshot age from the upload time, or deleted files can still be recovered from the bin. For Google Drive, add `--drive-use-trash=false` to `rclone delete`.

The backup directory is readable only by root, so run as root: configure the remote with `rclone config`, create the script, run it once by hand, and check that files arrive on the remote without errors. The PATH in cron is usually just `/usr/bin:/bin`; if rclone lives elsewhere, use its full path in the script (`command -v rclone` shows it).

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

The script below replaces the current database with an old snapshot, so don't drill on the production machine. Drill on another machine with another subdomain and a test bot; never use the production token. Add that subdomain to the Turnstile widget's allowed hostnames and use it as the drill machine's `http.public_base_url` and `turnstile.hostname`. Drill with a snapshot fetched from the off-site backup, and afterwards run `docker compose down` on the drill machine, then delete the snapshot, `data/` and the moved-out old database there; they hold production user data. Ideally destroy the drill machine afterwards; if you keep it for reuse, its host logs also hold production group and applicant IDs, so apply the log retention from section 4.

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

Move the old database out together with `-wal` and `-shm`. If you only replace `yabot.db`, the leftover WAL gets applied to the restored database.

After startup, check health; you want HTTP 200 and `"healthy":true`:

```sh
curl -i http://127.0.0.1:9090/healthz
```

A healthy `/healthz` only means the process and database are fine, not that join requests are coming in. Finish by sending a join request from a spare account in a test group and completing verification; the restore counts as successful only when it is approved. Once you're sure, delete the old database you moved out (`/opt/yabot/restore-old.*`). It contains user data, isn't covered by retention cleanup, and stays forever if left there.

Whether for disaster recovery or an upgrade rollback, restoring a snapshot brings back data deleted after the snapshot was taken:

- Users who deleted their personal data after the snapshot need to select "Delete my data" again.
- If deleted group data comes back and YaBot is no longer in that group, YaBot removes the group from the management interface once it confirms it has left, and a background task normally clears the group's data after the retention period for groups YaBot has left (30 days by default).
- If deleted group data comes back and YaBot is still in that group (for example, it was added back after the deletion), the data is kept as in normal use, and the group owner needs to select "Delete group data" again.

## 8. Signals to watch

There is no alerting system and the admin port is local only, so you have to log in and look. Counters reset on every restart; to see growth, compare two readings from the same run.

```sh
curl -s http://127.0.0.1:9090/metrics |
  grep -E '^yabot_(store_batch_aborts_total|maintainer_alerts_total|clock_skew_seconds|sender_(gate_paused|requests_total)|ingress_dead_letters_total)'
docker compose logs --tail=100
curl -i http://127.0.0.1:9090/healthz
```

**Store fault.** Should never happen. After 3 failed write batches in a row YaBot logs `store entered fault state` and exits with an error, and Docker restarts it. Look at the preceding `store batch failed` lines, disk space, the owner and mode of `data/`, disk I/O, and whether `yabot_store_batch_aborts_total` is growing.

**Verifier fault.** When the verification service itself fails (Cloudflare unreachable, for example), YaBot messages the maintainers, and the status channel too if one is set; a recovery message follows when it works again. To handle it, run a verification with the real widget and check the network from the server to Cloudflare. If alerts don't arrive, check whether "Message all maintainers" under "Service alerts" is off, private chat and channel permissions, `yabot_maintainer_alerts_total`, and `maintainer alert not delivered` or `maintainer alert dropped` in the log.

**Clock skew.** `yabot_clock_skew_seconds` should stay within 2 seconds either way; beyond that YaBot logs `Telegram clock skew exceeds threshold`. Check NTP and sync the system clock.

**Global 429 pause.** `yabot_sender_gate_paused{scope="global"}` is normally 0. It becomes 1 when Telegram asks for a wait longer than 30 seconds, or when all three kinds of Telegram methods (join request approval, sending messages, everything else) are paused. During that time `/healthz` returns 503 with `degraded: sender globally paused until …`. The service is still running and returns to 200 by itself when the pause ends, so don't restart for this. If it keeps happening, watch `outcome="retry"` in `yabot_sender_requests_total` (429, 5xx and network errors all count there) and find ways to send fewer requests.

**Dead letters.** `yabot_ingress_dead_letters_total` normally doesn't grow. If it does, read `update moved to dead letter` in the log, which has the update type and error; find which handler or which data keeps failing, and check the affected requests in Telegram. Dead letters are kept for 30 days by default.

## 9. Instances and tokens

**One token, one instance.** A second instance on the same `data/` can't get the lock on `data/yabot.lock` and exits. With the same token on another machine (or another directory), both poll for updates, Telegram returns 409, and YaBot exits on 409. But Docker starts it again, so the two instances keep knocking each other out until you stop one by hand. When moving to another machine, run `docker compose down` on the old one first, then start the new one.

## 10. Troubleshooting

- **getMe returns 401 or 404**: 401 means the token is wrong; check `.env`. 404 means the token is malformed or `telegram.api_server` is wrong (default `https://api.telegram.org`). Run `docker compose up -d` after fixing.
- **Turnstile reports a hostname mismatch**: the widget's domain, the domain in `http.public_base_url` and `turnstile.hostname` must match, and the site key and secret must come from the same real widget.
- **The page shows 502**: YaBot isn't running (`docker compose ps`), or the proxy can't reach `127.0.0.1:8080` (section 3, item 1).
- **No join requests after a restore or restart**: `/healthz` is fine but the log keeps saying `retry deleting Telegram webhook`, so ingress hasn't started polling; check the network to Telegram.
- **The Mini App won't open**: check DNS, the certificate and the Main Mini App URL in BotFather. Open `https://yabot.example.com/s/` directly; if that fails, look at the proxy and YaBot logs.
- **Database permission errors on startup**: `data/` and everything in it must belong to 65532 (`chown -R 65532:65532 /opt/yabot/data`).
- **The bot gets no join requests, or requests don't show the verification page**: check that Guard Mode is on, the group has assigned this bot as its join request guard, the test invite link requires approval, the bot is a group admin with invite users and restrict members rights, getMe returns `"supports_join_request_queries":true`, and there is no 409 in the log.
