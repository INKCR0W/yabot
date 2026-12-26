# YaBot

[简体中文](README.zh-Hans.md)

A self-hosted Telegram bot for managing groups, with join verification through Cloudflare Turnstile and a Mini App for group settings and lists.

## Features

- **Join verification**: handles join requests as the group's join request guard. Applicants open a verification page in Telegram, complete a Cloudflare Turnstile check, and are then approved automatically by default. Requests that Telegram does not open a page for receive a verification link by private message. Groups only: Telegram does not let channels assign a bot to handle join requests.
- **Per-group settings**: time limit, number of attempts, cooldown before reapplying, and whether failed, timed-out or unverifiable requests are declined or left for admins.
- **Join request surges**: when requests exceed a threshold, new ones are verified as usual, left for admins, declined, or ignored, as configured.
- **Mini App**: group owners check the bot's rights and status, change settings and copy them to other groups, view and filter the join request history, ban applicants, and manage the blacklist and command allowlist. Owners can let admins with ban rights or chosen members view records and handle bans.
- **Ad blocking** (optional): checks every message with text, sticker, and shared contact, along with the sender's name, and records, deletes, or deletes and bans, as configured. When needed, the sender's bio is checked too. With AI reviews, so is the channel shown on their profile, and both are also looked at regularly when members write, even if their messages are fine. Names and bios can also be checked when someone passes join verification, to leave suspicious requests for admins or decline them. Requires your own classifier service; YaBot does not include one.
- **Moderation commands**: `/ban` adds a user to the group blacklist and removes them from the group; `/unban` removes them from the blacklist. Access can be limited to the owner and admins with ban rights, or to the owner only; users on the command allowlist are always allowed.
- **Maintainer tools**: view all groups, manage a global blacklist (which can ban whole groups), send announcements to all group owners and a status channel, and receive alerts when the verification or classifier service fails.
- **Data deletion**: users can delete their own data, and group owners can delete their group's data.
- **Languages**: interface and messages in Chinese and English.

## Quick start

YaBot is published as the Docker image `inkcrow/yabot` and deployed with Docker Compose. It requires a domain, an HTTPS reverse proxy and a Cloudflare Turnstile widget.

See the [deployment guide](deploy/README.md) for the full steps.

## Privacy

Once deployed, the built-in privacy policy is served at `https://<your-domain>/s/privacy`. It explains in general terms what information is processed, what it is used for, and how to delete it.

YaBot stores only the data it needs to run. It does not write user IPs or profile photos to its database, and keeps no group message content except the messages recorded by ad blocking, which are deleted after 7 days. Join request records and ad records keep the name and username the person had at the time, and ad records may also keep the bio and the content of the channel on the profile; all of this is deleted with the record; other names are looked up from Telegram when they are displayed.

## Development

Requires Go (version in `go.mod`), Node.js and pnpm.

```sh
# Backend
go build ./...
go vet ./...
go test -race ./...

# Mini App
pnpm install
pnpm test
pnpm build
```

> [!NOTE]
> `pnpm build` writes the Mini App to `internal/platform/miniapp/static/dist`. This directory is committed, so commit the build output together with any frontend change.

## Feedback

Report bugs and suggestions in [GitHub Issues](https://github.com/a0love/yabot/issues).

## License

[AGPL-3.0](LICENSE)
