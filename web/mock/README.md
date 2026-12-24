Open `/v/?mock=unauthorized` or `/s/?mock=unauthorized` to select a scenario. Use `?mock=` to clear it.
Store `GET /api/v1/me/chats` as `<scenario>/me/chats/GET.json` with `{"status":200,"body":{}}`, or use `<scenario>/_default.json` for unmatched API requests.
For cursor pagination, store `GET /api/v1/chats/-1001234567890/blacklist?after=5130022871` as `<scenario>/chats/-1001234567890/blacklist/GET.after-5130022871.json`. The `before` cursor works the same way, e.g. `GET.before-1796631600000.88.json`, and so does the `status` filter, which comes first: `GET.status-declined.json`, `GET.status-declined.before-1796631600000.88.json`. Requests without that fixture use the route's ordinary `GET.json`.

A fixture file may also hold an array of responses: consecutive requests to that route get them in order, and the last one repeats.
The position is kept per dev-server process and resets when a page is loaded with `?mock=<scenario>` for that scenario, or when the dev server restarts.
A fixture may set `"delay"` (milliseconds) to hold its response back.
List rows carry no names: the pages ask `GET /api/v1/chats/<id>/names?ids=…` (or `/api/v1/maintainer/names`) for the rows in view. Its fixture `names/GET.json` lists every known name in the scenario regardless of `ids`; the page uses the IDs it asked for, so an ID the fixture leaves out shows as unknown.

Verify page scenarios (`/v/?mock=<name>`): `v-approved`, `v-processing`, `v-retry` (retry, then approved), `v-declined`, `v-queued`, `v-expired` (8-second countdown, then the session is expired), `v-error`, `v-deciding`, `v-closed`, `v-client-fail` (invalid site key fails twice, the report returns queued), `v-not-found`, `v-busy` (503, then the retry succeeds), and `unauthorized`.

In dev, `/v/` and `/s/` run inside a simulated Telegram frame (header with Back, bottom MainButton), so no fake launch
parameters are needed. Add `theme=dark`, `lang=en`, `start=c<chat_id>` (`/s/` only: open a chat directly, e.g.
`start=c-1001234567890`; `m` instead of `c` opens its missed join requests) or `tg=0` (plain browser, e.g. for `/s/privacy`).

Settings app scenarios (error scenarios hold one chat and only the routes needed to reach the error):

| Scenario | Shows |
|---|---|
| `stats-zero` | Seven days with no activity. Every date is selectable. The group also has zero blocks. |
| `stats-large` | 12,844 blocks today and much smaller counts on previous days. The group has a long name, two warning badges and 128,402 members. |
| `owner` | Four chats (the fourth has no other fixtures and is only a target for copying settings), seven days of statistics (12 blocks today, 31 on Wednesday), maintainer entry, settings, purge 202, delete my data 200, saves 200; the chat list says no language is saved; saving the language always answers English, whatever was chosen, because fixtures cannot echo the request body, and the chat list loaded after it again says none is saved. Member counts arrive after 0.8 s for the first chat and fail with 503 for the third (shown as –). In the first chat, the blacklist has two pages and the command allowlist has one. Preview and add `5512340987` (known) or `904411235` (404). List and join request names arrive after 0.8 s; `77310045`, `7782323845`, `5512340988` and `80044512` have none and show their ID. Adding reloads the list; from its third load on (the commands settings page loads it for the count), the first chat's command allowlist includes `5512340987`, other lists stay unchanged. The first chat's join request settings keep records for 30 days; its join request records have two pages covering every status, reason and client failure text (one unknown reason, shown without text), dated 5–8 December 2026 (UTC+8), so only on 8 December do the first groups read 今天 and 昨天. Tapping a join request opens the applicant's details after 0.6 s: `6013245871` has a full profile, `6630012874` has left, `5338190246` is banned, `6200457712` is restricted, `7120459083` is an admin, `5120448831` has history but no profile, and any other applicant answers 404. Applicants and their channels have no usernames, since a made-up username may belong to a real Telegram account. The second chat has no join request records; the third has no fixture and shows the error page. The first chat's first page has names saved with the requests, the other pages look them up; searching for `Alice` or `nobody` has its own answer, anything else in Latin letters shows the unsearched list. The first chat's filters have matching records, 已拒绝 on two pages and 已通过 after 1.5 s; the second chat's are empty. Banning takes 1.5 s: `6013245871` is removed, `6630012874` is absent, `6200457712` lacks the bot permission, `5120448831` turns out to be an admin; `5338190246` is already on the blacklist and can be taken off. An applicant with a ban or removal answers each load of the details with the next state, so opening one again without banning also shows it banned. Copying the first chat's settings succeeds, then answers 403, then succeeds. The first chat's access allowlist holds `7120045537`; choosing `7120045531` from the admins (they arrive after 0.6 s) adds it, `7120045534` answers 409. Saving the access settings always answers that admins may manage. The other chats have an empty allowlist and no other admins. A fifth group, `-1001234567894`, is shared by another owner: its chat page is the one a manager sees, with join requests, applicant `7120045618` and a blacklist. |
| `admins-busy` | 503 when loading the admins on the access allowlist page; Retry succeeds |
| `manager-lost` | Only a shared group on the home page. Its chat page loads once; opening it again or returning to the app answers 403: claim page, where claiming is refused |
| `list-full` | 409 `limit_reached` when adding `5512340987` to the group blacklist or banning it from its join request; removing `77310045` returns 503, shown under its row |
| `maintainer` | All groups, read-only settings (second group returns 404), global blacklist (preview `5512340987` or `@promo_group`; from its second load on the list includes `5512340987`; the first group has no title; user names arrive after 0.8 s), alert settings, ad detection (the tests answer an ad after AI review in 1.3 s, then a normal message, then a failed review), the update settings (the first change answers rolling updates, every later one also answers automatic updates on), and announcement progress from empty through running to finished after sending |
| `updates-off` | The updates page of a program that cannot be updated |
| `alerts-invalid` | 422 `channel_unavailable` when saving fault alerts |
| `announce-busy` | 409 `conflict` when sending an announcement, then running and finished progress for the other announcement |
| `not-maintainer` | Maintainer entry is visible, but maintainer requests return 403 |
| `unauthorized` | 401 on every request: the reopen page |
| `forbidden` | 403 on the chat page: claim page; claiming answers 403 `bot_not_admin` |
| `forbidden-save` | 403 when saving the join request settings: claim page; claiming succeeds and the chat page loads |
| `conflict` | 409 when saving the join request settings: banner above the form |
| `invalid` | 422 when saving the join request settings: errors under two fields |
| `busy-load` | 503 when loading the chat page: full page with Retry |
| `busy-purge` | 503 when deleting the group data: error under the 删除本群数据 row |
| `empty` | No chats |
