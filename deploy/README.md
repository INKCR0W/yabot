# Deploying YaBot

[简体中文](README.zh-Hans.md)

YaBot is deployed with Docker Compose from the image `inkcrow/yabot`. Each instance lives in one directory that holds its config, secrets, database and backups. This guide uses `/opt/yabot`; replace `yabot.example.com` with your domain.

## Prerequisites

- A Linux server with Docker and the Compose plugin (`docker compose version` prints a version), with inbound TCP 80 and 443 open.
- A domain pointing to the server, and a web server on the same machine that can act as an HTTPS reverse proxy (Nginx, 1Panel or aaPanel).
- A bot created in BotFather and its token.
- A Cloudflare account for the Turnstile widget.
- An off-site backup target, such as SFTP on another machine or S3-compatible storage without versioning.

> [!WARNING]
> One bot token can run only one instance, including test environments. If two instances use the same token, Telegram returns 409 and the instances keep knocking each other out. When moving to a new server, run `docker compose down` on the old one before starting the new one.

## Installation

### 1. Configure BotFather

1. Turn on Guard Mode, Allow Groups and Group Privacy.
2. Set the Main Mini App URL to `https://yabot.example.com/s/`.
3. Set the privacy policy link to `https://yabot.example.com/s/privacy` (YaBot's built-in full privacy policy).
4. Set the default admin rights to `invite_users` and `restrict_members`, plus `delete_messages` if you connect a classifier service for [ad blocking](#ad-blocking) (YaBot also sets them on every start).
5. Keep Inline, Secretary, Bot-to-Bot, Threaded, Guest and Bot Management off.
6. Remove command menus previously set for this token.

With `telegram.commands = true` (the default), YaBot maintains the `/start` menu for private chats and the `/ban`, `/unban` menu for group admins. Old menus in other scopes or languages must be deleted by hand. The script below prompts for the token (input is hidden). Add one line per old menu with its scope, group ID and language, following the examples; success prints `"ok":true`.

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

### 2. Create a Turnstile widget

Create a production Turnstile widget in Cloudflare with your domain as its hostname (the same domain as `http.public_base_url`), and note the site key and secret.

> [!NOTE]
> Cloudflare's public test keys fail the backend check. Use a production widget.

### 3. Download the files

Run the following as root (`sudo -i`). The script installs the latest release and pins the image to that version.

```sh
(
  set -e
  test ! -e /opt/yabot/.env
  install -d -m 0750 /opt/yabot
  cd /opt/yabot
  version=$(curl -fsSL -o /dev/null -w '%{url_effective}' https://github.com/a0love/yabot/releases/latest)
  version=${version##*/v}   # for a specific version, replace these two lines with version=1.2.3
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

The script stops at the first failed step and does nothing if `.env` already exists. `data/` is owned by 65532, the non-root user YaBot runs as inside the image.

> [!NOTE]
> The config file and the image must come from the same version. YaBot refuses to start on config keys it does not recognize.

### 4. Fill in the configuration

In `.env`:

| Variable | Description |
| --- | --- |
| `YABOT_TELEGRAM_TOKEN` | Bot token |
| `YABOT_TURNSTILE_SECRET` | Turnstile secret |
| `YABOT_HMAC_KEY` | The string printed by `openssl` in the previous step. Keep a separate copy; it is needed to migrate or restore |
| `TZ` (optional) | Time zone for log times, such as `Asia/Shanghai`. Defaults to the host time zone |

In `config.toml`:

| Key | Description |
| --- | --- |
| `http.public_base_url` | `https://yabot.example.com` |
| `turnstile.site_key` | Turnstile site key |
| `maintainer.user_ids` | Telegram user IDs of the maintainers |
| `stats.timezone` | IANA time zone for daily verification counts, such as `Asia/Singapore`. Defaults to `UTC`. Changes apply only to new counts. |

Leave the other keys at their defaults; the comments in the file describe them.

> [!NOTE]
> Each maintainer must send `/start` to the bot in a private chat once, or they will not receive alerts and new version notices. To use a status channel, make the bot a channel admin (post messages and invite users), then set the channel under "Service alerts" in the Mini App.

### 5. Configure the reverse proxy

YaBot listens only on `127.0.0.1:8080`; the web server provides HTTPS. The reverse proxy must:

- Run on the same machine and forward to `http://127.0.0.1:8080` (YaBot only trusts proxy headers from 127.0.0.1).
- Set `X-Forwarded-For $proxy_add_x_forwarded_for` explicitly (otherwise clients can forge their IP and per-IP rate limiting stops working).
- Serve HTTPS (Telegram opens Mini Apps only over https).
- Keep `$request` and `$http_referer` out of the access log (private verification links carry a `?t=` ticket). The simplest option is `access_log off;`.
- Not enable gzip or change `Content-Security-Policy` (YaBot handles both).

Nginx example:

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    access_log off;   # request lines can carry a ?t= ticket
}
```

In 1Panel or aaPanel, create a reverse proxy site targeting `http://127.0.0.1:8080`, request a certificate and enable HTTPS, then check that the generated config contains `X-Forwarded-For` and that the access log is off.

> [!NOTE]
> If the panel's Nginx runs in a container without host networking, its 127.0.0.1 is the container itself and every request returns 502.

#### Cloudflare proxy (orange cloud)

DNS only (grey cloud) is recommended. With the proxy on, you must restore the real client IP in the server block; otherwise every client IP YaBot sees is a Cloudflare node and per-IP rate limiting puts many users in one bucket. Take the ranges from <https://www.cloudflare.com/ips/>, add both IPv4 and IPv6, and keep them up to date.

```nginx
set_real_ip_from 173.245.48.0/20;   # one line per Cloudflare range
set_real_ip_from 2400:cb00::/32;
real_ip_header CF-Connecting-IP;
# in location, use: proxy_set_header X-Forwarded-For $remote_addr;
```

### 6. Start and verify

In `/opt/yabot`, run:

```sh
docker compose up -d
curl -i http://127.0.0.1:9090/healthz
```

`/healthz` should return 200 with `"healthy":true`. Alternatively, import `/opt/yabot/docker-compose.yml` in 1Panel under Containers → Compose → Create → choose by path.

> [!NOTE]
> Manage each instance one way only. If the command line and 1Panel each start a container, the later one cannot get the data directory lock and keeps restarting.

After starting:

1. Open `https://yabot.example.com/s/` and check that the page loads with a valid certificate.
2. Add the bot to a test group as an admin and assign it as the group's join request guard in the group settings.
3. Send a join request from another account and complete verification. The installation works once the request is approved.

### 7. Set log retention

Container logs go to journald and contain `user_id` and `chat_id`. Keep them for 30 days at most. Set this on the host (it applies to every service on the machine):

```sh
install -d /etc/systemd/journald.conf.d
printf '[Journal]\nMaxRetentionSec=30day\nMaxFileSec=1day\n' > /etc/systemd/journald.conf.d/retention.conf
systemctl restart systemd-journald
```

> [!NOTE]
> On systems with rsyslog (Ubuntu, for example) logs also go to `/var/log/syslog`; its logrotate cycle must not exceed 30 days either.

### 8. Configure off-site backup

YaBot takes a daily snapshot with `VACUUM INTO` in `data/backup/`, logs `store backup published`, and keeps `store.backup_keep` snapshots locally (default 7).

> [!WARNING]
> Off-site sync is required. The remote must keep only 7 days as well, so that data users have deleted does not stay in backups for long. Sync only the snapshots, never the live `data/yabot.db` and its `-wal` and `-shm` files.

The remote must preserve file modification times and delete without a recycle bin. For Google Drive, add `--drive-use-trash=false` to `rclone delete`; for SFTP, set `known_hosts_file` during configuration.

1. As root, run `rclone config` to configure the remote.
2. Create the sync script and run it once by hand to confirm that files reach the remote. Replace `backup-remote:yabot` with your remote and path (for S3, `remote:bucket/prefix`).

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

3. Run `crontab -e` and add a daily job: `0 4 * * * /usr/local/sbin/yabot-offsite-backup`. The PATH in cron is usually only `/usr/bin:/bin`; if rclone is elsewhere, use its full path in the script (`command -v rclone` shows it).
4. Check the dates of the newest and oldest remote snapshots regularly (cron failures are not reported).
5. Before going live, run one drill as described in [Restore](#restore).

### Ad blocking

Optional. YaBot does not judge messages itself: it asks a classifier service that you run on the same server. YaBot includes neither a service nor a model. Without one, nothing about ad blocking is shown in the Mini App.

Set `service_url` under `[ads]` in `config.toml`, for example `http://127.0.0.1:8090` (plain HTTP on a loopback address, without a path), and run `docker compose up -d --force-recreate`. Then open "Ad detection" on the maintainer page to see whether the service works and to try out messages. Group owners turn ad blocking on for each group; it is off by default. They can also have the name and bio of applicants checked after join verification: under "Join request verification", choose what happens "When the name or bio looks like an ad". The bot needs the right to delete messages in groups that delete ads.

The service answers three requests with status 200 and JSON:

| Request | Body | Answer |
| --- | --- | --- |
| `GET /healthz` | None | `{"model":"v1","review":true}`, within 3 seconds: the model version, and whether an AI service is configured for reviews |
| `POST /v1/check` | `{"text":"…","name":"…","bio":"…","channel":"…"}` | A result, within 5 seconds |
| `POST /v1/review` | `{"text":"…","name":"…","bio":"…","channel":"…"}` | A result that takes the AI service's opinion into account, within 25 seconds. Without an AI service: any other status with `{"error":"review_disabled"}` |

A result looks like `{"ad":"yes","ad_score":0.98,"part":"text","adult":false,"adult_score":0.01,"profile":false,"model":"v1"}`. `ad` is `yes`, `no` or `unsure`; `part` says whether the ad is in the `text` (the message), the `name`, the `bio` or the `channel`, and may be empty when `ad` is `no`; scores are between 0 and 1; `model` must not be empty. `name` and `bio` are the sender's and may be empty, and `text` is empty when an applicant is checked, `text` and `name` when a profile is checked by itself; the service should judge each of them, so that ads in a name are found too. `channel` is the channel on the sender's profile, and is left out when there is nothing to say. In review requests it is the name, the description and the start of the newest pinned message of the channel, one per line. In `/v1/check` it is only the name, and only there when a profile is checked by itself. Judge it like the bio: when it is suspicious, answer `unsure` with `part` as `channel`, not `yes`.

YaBot checks every message with text in the group, and again after an edit. Stickers and shared contacts are checked too: `text` is then the name of the sticker pack or of the contact, without the phone number. At first it sends only the text and the name, leaving `bio` empty. As for `profile`, `/v1/check` returns `true` when it takes the sender's profile to judge the message: the text itself is unsure, or it may be sending its readers to the profile ("see my bio", for example). `/v1/review` returns `true` only when the text sends its readers there. Do not return `true` when only the name is unsure, which would look up the profile for every message that person writes, or when only adult content makes the message unsure, which would easily misjudge ordinary members. If `/v1/check` returns `true` and `ad` is not `yes`, YaBot looks up the bio and the channel and asks for a review of them together with the text and the name. If `/v1/check` missed it and only the review says so, again with `ad` not `yes`, YaBot looks them up and asks for another review. If `/v1/check` returned `profile` as `true` but AI reviews are off in the group or the review fails, YaBot asks `/v1/check` again with the bio instead. The review should answer `unsure` when it finds that the text sends people to the profile but `bio` and `channel` are both empty; otherwise such messages leave no record. If any other later request fails, the last successful result counts: when the second review fails, for example, the result of the first. Without `profile`, YaBot never checks the bio and channel together with a message, and reports no error; the separate check described below still happens.

Profiles checked by themselves: in groups with AI reviews on, when a message is normal, YaBot also looks at the sender's profile, usually once a day for each person. In this `/v1/check` request, `text` and `name` are empty strings, and `channel` is left out if empty. If `ad` is not `no`, YaBot asks for a `/v1/review` with the text, the name and the rest of the channel as well, and the result is handled by the group's settings like that of any other check. If this review fails, the message counts as normal.

Answers may have up to 4 KB, and requests up to about 30 KB. YaBot sends at most 8 checks and 4 reviews at a time, and each must be answered within its limit. When there are more messages than the service can keep up with, the rest are let through unchecked and counted in the metrics `yabot_ads_dropped_total` and `yabot_ads_checks_total{outcome="canceled"}`. For messages and applicants, YaBot asks for a review only when `ad` is `unsure`, or when `profile` is `true` and `ad` is not `yes`; the test on the maintainer page can ask for one every time. Checking an applicant has to fit into the 8 seconds that it shares with the Turnstile check; after that they are approved, so an AI service that takes longer than a few seconds has no effect there. If the first check fails, the message or applicant is let through. If the first review fails, the result of the check counts, and applicants are let through.

> [!NOTE]
> With reviews, message text, the name and bio of senders and applicants, and what the channel on a sender's profile says leave your server for the AI service you chose. The built-in privacy policy says so in general terms. The service should not store or log what it receives, because YaBot cannot delete such copies when users delete their data. It may remember in memory how the AI service scored a name or bio, for up to 24 hours and as a hash. We recommend that: the name is sent with every message, so someone whose name is `unsure` causes a review with each message they write. Requests carry no credentials: let the service listen on a loopback address only.

## Operations

### Common commands

In `/opt/yabot`:

```sh
docker compose up -d                   # start; also after editing .env or docker-compose.yml
docker compose restart                 # restart; after editing config.toml
docker compose stop                    # stop
docker compose logs --tail=100 -f      # logs
curl -i http://127.0.0.1:9090/healthz  # health check
```

> [!NOTE]
> - After editing `config.toml` in place (with `nano`, for example), run `restart`. If the file was replaced (`sed -i`, some panel editors), run `docker compose up -d --force-recreate`.
> - `.env` is read only when the container is created; run `docker compose up -d` after changing it.
> - A restart never approves a request twice. After a long outage, requests past their handling window are left for group admins to approve by hand.

### Upgrade

When a new version is out, YaBot messages every maintainer privately (each must have sent `/start` to the bot once). Select "Update" in the message, or use [automatic updates](#automatic-updates). The container does not restart. The service pauses briefly during the switch: new web requests usually wait a moment and then complete, but a few may have to be repeated. YaBot checks for new versions a minute or two after it starts, then every hour.

You must [upgrade by image](#upgrade-by-image) instead if:

- The current version does not have the update button yet (the first upgrade from such a version).
- You built the program yourself, or use a prerelease image such as `-rc`.
- `update.check = false`.
- The new version changed the signing key (the notes of a published release say so). The old version then sends no notice, and every `update check failed` in its log mentions `manifest signature does not match`. With rolling updates, a check also fails while a new build is being published; this clears up once the build is complete.

#### Update with the button

1. [Find and record the running version](#find-the-running-version) (needed to roll back), and back up the config: `cp config.toml config.toml.bak`.
2. Select "Update". YaBot switches only after the new version has been downloaded and has passed its checks. If the download or a check fails, the running service is not affected.
3. If the message says that the database will be upgraded, select "Update anyway" once you accept the consequences it describes. The switch takes a snapshot `data/backup/yabot-premigrate-*.db` automatically.
4. After you receive "Updated to …", add new keys from the new version's `deploy/config.example.toml`, then restart.

The update is complete once the new version has worked for a minute or two; it then sends "Updated to …". If it exits before that, the container restarts, returns to the previous version and tells the maintainers. It does not return automatically if:

- The new version has already upgraded the database. The log shows `cannot roll back the unconfirmed release`, and YaBot keeps trying to start the new version. If it never starts, follow [Rollback](#rollback).
- The new version hangs without exiting. Run `docker compose restart` to return. If the database has already been upgraded, YaBot does not return; follow [Rollback](#rollback) instead.

> [!NOTE]
> - Until you receive "Updated to …", do not restart the container, or it may return to the previous version (select "Update" again). Do not add config keys that only the new version knows either: the previous version could not start, so the automatic return would not work.
> - The notice can occasionally fail to arrive. `release confirmed` for the new version in the log also means that the update is complete.
> - The button does not change `docker-compose.yml` or the image. `docker ps` still shows the image version; see [Find the running version](#find-the-running-version). System files in the image, such as CA certificates, are updated only by an image upgrade.

#### Choose an update channel

Choose it in the Mini App under "Maintainer" → "Updates". It applies to the whole bot:

- **Stable** (default): offers only published releases.
- **Rolling**: offers the latest development build of the `main` branch, with a version such as `v1.2.1-edge.57`. This is the default with the `edge` image.

After you switch, "Update" buttons you received earlier still work.

> [!WARNING]
> Development builds are not checked as releases and have no image with a fixed version, so if one fails you may have to wait for a fix. Use stable if the bot has to keep running. Switching from rolling back to stable does not downgrade: the next update is a higher stable release.

#### Automatic updates

Turn on "Automatic updates" in the Mini App under "Maintainer" → "Updates". It is off by default. Turning it on starts a check at once. From then on, every new version that a check finds is installed. All maintainers get a private message before the switch, "Updating to …", and another afterwards, "Updated to …".

In these cases nothing is installed automatically. Maintainers get a private message with a button and decide:

- The new version upgrades the database.
- The new version cannot be downloaded, does not pass its checks, or the switch fails.
- An announcement is being sent, or another update is in progress.
- The version has just failed to start and YaBot returned from it. After a restart of the container it is tried once more; to prevent that, turn automatic updates off first.

> [!WARNING]
> YaBot returns to the previous version automatically under the same conditions as in [Update with the button](#update-with-the-button): only if the new version exits before it is confirmed (the log shows `release confirmed`) and has not upgraded the database. Later problems have to be handled by hand. If the bot stays unresponsive, run `docker compose restart`. Together with rolling updates, development builds that were not checked as releases are installed as well. Keep a backup of `config.toml` whenever you change it. Before rolling back, find the version that ran before: an "Updated to …" message can be missed, so also check `version` in the `starting YaBot` line logged at each start.

#### Upgrade by image

1. [Find and record the running version](#find-the-running-version) (needed to roll back), and back up the config: `cp config.toml config.toml.bak`.
2. Update `config.toml` against the new version's `deploy/config.example.toml`. When switching versions, also change `image` in `docker-compose.yml`.
3. Pull and start the new version:

   ```sh
   docker compose pull
   docker compose up -d
   docker compose logs --tail=100 -f
   ```

When a new version migrates the database, it first takes a snapshot `data/backup/yabot-premigrate-*.db` automatically.

> [!NOTE]
> Once the image version changes, the image decides, and versions installed by updates are no longer used. Do not change to an image older than the running version; to go back, follow [Rollback](#rollback).

#### Find the running version

Run this as root:

```sh
readlink "/proc/$(docker inspect --format '{{.State.Pid}}' "$(docker compose ps -q yabot)")/exe"
```

Output ending in `release/v1.2.3/yabot` means that v1.2.3, installed by an update, is running (a development build looks like `v1.2.1-edge.57`). `/usr/local/bin/yabot` means that the version in the image is running. In that case, read the version of the image:

```sh
docker inspect --format '{{index .Config.Labels "org.opencontainers.image.version"}}' "$(docker compose ps -q yabot)"
```

If the output is not a release version such as `1.2.3` (with `edge`, for example), record the digest of the image instead:

```sh
docker image inspect --format '{{index .RepoDigests 0}}' "$(docker inspect --format '{{.Image}}' "$(docker compose ps -q yabot)")"
```

### Rollback

1. Set `image` in `docker-compose.yml` to the version recorded before the upgrade, such as `inkcrow/yabot:1.2.3` (image tags do not have the leading `v` of the version; a recorded digest is used as it is, like `inkcrow/yabot@sha256:…`), then run `docker compose pull`. Do not continue if the pull fails: development builds installed by an update (`v1.2.1-edge.57`) have no image of their own, so this procedure cannot return to them. If a development build does not start, wait until a fix is published, set `image` to `inkcrow/yabot:edge`, then run `docker compose pull` and `docker compose up -d`.
2. Stop the container: `docker compose stop`.
3. Delete versions installed by updates: `rm -rf data/release`.
4. Restore the config: `cp config.toml.bak config.toml` (the old version does not recognize new config keys and fails with `unknown TOML keys`). If automatic updates are on, also set `check = false` under `[update]` in `config.toml`; otherwise YaBot soon installs the version again that you are leaving. Once a fix is published, change it back to `true` and restart.
5. If the new version changed the database schema, use the [restore](#restore) script to put back the pre-migration snapshot `yabot-premigrate-*.db` created by this upgrade; the script also starts the container. Otherwise run `docker compose up -d`. If you are not sure, start it first: when the old version refuses to start with `store migration component … binary knows version …` in the log, the snapshot is needed.

> [!WARNING]
> - Complete steps 1 to 4 before restoring the snapshot. In the reverse order, the new version migrates the snapshot again.
> - Data written after the snapshot is lost.
> - Pre-migration snapshots are also pruned by `store.backup_keep` (default 7). Roll back as soon as possible.

### Restore

Restore into the version that matches the snapshot. A daily snapshot matches the version that was [running](#find-the-running-version) when it was taken; a pre-migration snapshot `yabot-premigrate-*.db` matches the version **before** the upgrade. On another machine, set `image` to that version (for a version that is not a release, the digest recorded at that time; a development build installed by an update has no digest, so use an `inkcrow/yabot:edge` image that is not older than it, and run `docker compose pull` first), and do not copy `data/release/`.

The snapshot also restores the automatic updates setting it was taken with. To keep YaBot from installing a new version after it starts, first set `check = false` under `[update]` in `config.toml`. Once you have checked the restore, change it back to `true` and restart.

Run as root during a maintenance window, with `snapshot` set to the snapshot to use (a file in `data/backup/` or one fetched from off-site):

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

The script moves the old database out together with `-wal` and `-shm` (if only `yabot.db` is replaced, the leftover WAL is applied to the restored database).

After restoring:

1. Run `curl -i http://127.0.0.1:9090/healthz` and confirm it returns 200.
2. Send a join request in a test group from another account and complete verification. The restore is complete only when the request is approved (`/healthz` reflects only the process and database).
3. Delete the moved-out database `/opt/yabot/restore-old.*`. It contains user data and is not covered by retention cleanup.
4. Handle deleted data that the snapshot brought back:
   - Users who deleted their personal data after the snapshot must select "Delete my data" again.
   - Bot no longer in the group: once YaBot confirms it has left, it removes the group from the management view and clears its data after the removed-group retention period (30 days by default).
   - Bot still in the group (for example, added back after the deletion): the owner must select "Delete group data" again.

> [!WARNING]
> Do not drill restores on the production server. Use another machine, a test bot (never the production token) and a subdomain; add the subdomain to the Turnstile widget's hostnames and use it as the drill machine's `http.public_base_url`. After the drill, run `docker compose down`, then delete the snapshot, `data/` and the moved-out database (they contain production user data).

## Troubleshooting

### Signals

YaBot has no alerting system, and the admin port listens only locally. Use the commands below to read metrics, logs and health. Counters reset on every restart; to measure growth, compare two readings from the same run.

```sh
curl -s http://127.0.0.1:9090/metrics |
  grep -E '^yabot_(store_batch_aborts_total|maintainer_alerts_total|clock_skew_seconds|sender_(gate_paused|requests_total)|ingress_dead_letters_total)'
docker compose logs --tail=100
curl -i http://127.0.0.1:9090/healthz
```

| Signal | Symptom | Action |
| --- | --- | --- |
| Store fault | Log shows `store entered fault state`, preceded by `store batch failed`; `yabot_store_batch_aborts_total` grows. The process exits and Docker restarts it | Check disk space, the owner and permissions of `data/`, and disk I/O |
| Verifier fault | Maintainers receive an alert (and the status channel, if configured); a recovery notice follows | Complete a verification with the production widget and check the network from the server to Cloudflare. If alerts do not arrive, check whether "Message all maintainers" under "Service alerts" is off, private chat and channel permissions, `yabot_maintainer_alerts_total`, and `maintainer alert not delivered` or `maintainer alert dropped` in the log |
| Ad classifier fault | Maintainers receive an alert that the ad classifier service or AI reviews are failing (and the status channel, if configured); a recovery notice follows | Open "Ad detection" on the maintainer page to see the state of the service, and check the service's own log. In YaBot's log, `classifier request failed` gives the reason. While checks fail, messages are let through; while only reviews fail, the results of the checks count |
| Clock skew | `yabot_clock_skew_seconds` beyond 2 seconds either way; log shows `Telegram clock skew exceeds threshold` | Check NTP and sync the system clock |
| Global 429 pause | `yabot_sender_gate_paused{scope="global"}` is 1; `/healthz` returns 503 with `degraded: sender globally paused until …` | Do not restart; it recovers when the pause ends. If it recurs, watch `outcome="retry"` in `yabot_sender_requests_total` and reduce outgoing requests |
| Dead letters | `yabot_ingress_dead_letters_total` grows; log shows `update moved to dead letter` | Find the cause from the update type and error in the log, and check the affected requests in Telegram. Dead letters are kept for 30 days by default |

### Common problems

- **getMe returns 401 or 404**: 401 means the token is wrong; check `.env`. 404 means the token is malformed or `telegram.api_server` is wrong (default `https://api.telegram.org`). Run `docker compose up -d` after fixing it.
- **An update fails**: `update failed` in the log gives the reason. If the download failed, check the network from the server to GitHub. The partition that holds `data/` must not be mounted with `noexec` or be full. Then select "Retry" or "Update" in the message.
- **Turnstile reports a hostname mismatch**: The widget's domain must match the domain in `http.public_base_url`, and the site key and secret must come from the same production widget.
- **The page returns 502**: YaBot is not running (check with `docker compose ps`), or the reverse proxy cannot reach `127.0.0.1:8080`.
- **No join requests after a restore or restart**: If `/healthz` is healthy but the log keeps showing `retry deleting Telegram webhook`, YaBot has not started polling yet. Check the network from the server to Telegram.
- **The Mini App does not open**: Check DNS, the certificate and the Main Mini App URL in BotFather. Open `https://yabot.example.com/s/` directly; if it fails, check the reverse proxy and YaBot logs.
- **Database permission errors on startup**: `data/` and its files must be owned by 65532: `chown -R 65532:65532 /opt/yabot/data`.
- **No join requests, or requests do not show the verification page**: Confirm that Guard Mode is on; the group has assigned this bot as its join request guard; the test invite link requires approval; the bot is a group admin with invite users and restrict members rights; getMe returns `"supports_join_request_queries":true`; and the log shows no 409.
