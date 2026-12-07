Open `/v/?mock=unauthorized` or `/s/?mock=unauthorized` to select a scenario. Use `?mock=` to clear it.
Store `GET /api/v1/me/chats` as `<scenario>/me/chats/GET.json` with `{"status":200,"body":{}}`, or use `<scenario>/_default.json` for unmatched API requests.

A fixture file may also hold an array of responses: consecutive requests to that route get them in order, and the last one repeats.
The position is kept per dev-server process and resets when a page is loaded with `?mock=<scenario>` for that scenario, or when the dev server restarts.

Verify page scenarios (`/v/?mock=<name>`): `v-approved`, `v-processing`, `v-retry` (retry, then approved), `v-declined`, `v-queued`, `v-expired` (8-second countdown, then the session is expired), `v-error`, `v-deciding`, `v-closed`, `v-client-fail` (invalid site key fails twice, the report returns queued), `v-not-found`, `v-busy` (503, then the retry succeeds), and `unauthorized`.
Outside Telegram the native MainButton does not exist. To see it, append fake launch parameters, e.g. `#tgWebAppData=user%3D%257B%2522id%2522%253A1%252C%2522language_code%2522%253A%2522zh%2522%257D%26hash%3Dx&tgWebAppVersion=8.0&tgWebAppPlatform=web`, then read `Telegram.WebApp.MainButton` in the console and press it with `Telegram.WebView.receiveEvent("main_button_pressed")`.

In dev, `/s/` runs inside a simulated Telegram frame (header with Back, bottom MainButton). Add `theme=dark`, `lang=en`,
`start=c<chat_id>` (open a chat directly, e.g. `start=c-1001234567890`) or `tg=0` (plain browser, e.g. for `/s/privacy`).

Settings app scenarios (error scenarios hold one chat and only the routes needed to reach the error):

| Scenario | Shows |
|---|---|
| `owner` | Three chats, maintainer entry, settings, privacy, purge 202, delete my data 200, saves 200 |
| `unauthorized` | 401 on every request: the reopen page |
| `forbidden` | 403 on the chat page: claim page; claiming answers 403 `bot_not_admin` |
| `forbidden-save` | 403 when saving the join request settings: claim page; claiming succeeds and the chat page loads |
| `conflict` | 409 when saving the join request settings: banner above the form |
| `invalid` | 422 when saving the join request settings: errors under two fields |
| `busy-load` | 503 when loading the chat page: full page with Retry |
| `busy-purge` | 503 when deleting the group data: banner on the chat page |
| `empty` | No chats; privacy has no fixture, so its API sections show the unavailable state |
