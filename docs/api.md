# HTTP API reference

Wavelet's HTTP API serves everything the command line and the MCP tools can do, and more: linking and unlinking
accounts, reading and exporting chats, downloading media, fetching older history, transcribing voice notes, sending,
and changing some settings while it runs. The [README](../README.md#http-api) has a shorter overview.

- Base URL: `http://127.0.0.1:8780` (the port is `LISTEN`).
- JSON in and out, UTF-8. Send `Content-Type: application/json` with every `POST` and `PATCH`, even an empty body
  (`{}`): requests without it are refused (415), so a web page can't send them from your browser.
- With `API_TOKEN` set, send `Authorization: Bearer <token>` (else 401).
- Only the host names in `ALLOWED_HOSTS` are served (else 403): this stops other web sites reaching the API through
  your browser.
- Times are ISO 8601: `2026-12-17T20:25:00+02:00`, `2026-12-17T18:25:00Z`, or a date, `2026-12-17`.

## Names

- **Accounts** are named by phone number in international form without `+` (`447700900123`) on WhatsApp, and
  `tg:447700900123` on Telegram. `account` may be written with `+`, spaces or dashes. A WhatsApp account linking by
  QR code is called `new` until it links; a Telegram one, `tg:new`.
- **Chats** are WhatsApp JIDs (`447700900123@s.whatsapp.net` a person, `120363000000000000@g.us` a group,
  `…@lid` a person WhatsApp hides the number of) or Telegram IDs (`tg:123` a person, `tg:-456` a group,
  `tg:-1001234567890` a supergroup or channel). A WhatsApp person may also be written as a phone number
  (`+44 7700 900123`). In a path, encode `+` and spaces (`%2B44%207700%20900123`).
- **`account` is optional** where it is a parameter: reads cover every account, and an action uses the one account
  that has the chat. When several accounts have the chat (a group two of your numbers are in), say which: the answer
  is otherwise 409.
- **Message IDs** are unique on WhatsApp. Telegram numbers messages per chat (and per account), so give the chat
  with a Telegram message ID.

## Errors

A failed request answers `{"error": "what went wrong"}` (the routes inherited from the old bridge, `/api/download`,
`/api/transcribe` and `/api/send`, answer `{"success": false, "error": "..."}`), with:

| Status | When |
|---|---|
| 400 | The request can't be done as asked: bad JSON, an unreadable phone number or time, a message with no media |
| 401 | Missing or wrong `API_TOKEN` |
| 403 | Sending while Wavelet is read-only (`READ_ONLY`), or a host not in `ALLOWED_HOSTS` |
| 404 | No such account, chat, message or file (also: WhatsApp deleted an old file from its servers and the phone didn't upload it again) |
| 409 | Already linked, or an ID that matches several chats or messages (say which account or chat) |
| 415 | A `POST` or `PATCH` without `Content-Type: application/json` |
| 500 | Something failed inside Wavelet (the database, for example): see its log |
| 501 | Telegram or transcription isn't set up (`TELEGRAM_API_ID`, `TRANSCRIBE_URL`) |
| 503 | The account isn't connected right now: try again shortly |

## Service

### `GET /api/health`

`{"ok": true, "version": "0.1.0"}`. Needs no linked account; good for health checks.

### `GET /api/status`

```json
{"connected": true, "linked": true, "accounts": [ … ], "database": "PostgreSQL",
 "read_only": false, "auto_download_chats": 0, "version": "0.1.0", "server_time": "2026-12-21T09:00:00+02:00"}
```

`connected`: every linked account is connected. `linked`: at least one is. `read_only`: sending is off. `accounts`: as in `GET /api/accounts`.

### `GET /api/settings`

The settings in effect (never the token, the Telegram API hash or a password):

```json
{"database": "PostgreSQL", "device_name": "Wavelet", "read_only": true,
 "auto_download_chats": [], "media_dir": "C:\\Users\\me\\.wavelet\\media", "api_token_required": false,
 "telegram": true, "transcribe": "auto", "changed_over_api": ["read_only"]}
```

`transcribe` is `auto` (new voice notes as they arrive), `on request` or `off`. `changed_over_api` lists the
settings changed with `PATCH /api/settings`.

### `PATCH /api/settings`

Changes `READ_ONLY` and `AUTO_DOWNLOAD_CHATS` while Wavelet runs. Give either or both; the list replaces the whole one:

```json
{"read_only": true, "auto_download_chats": ["+44 7700 900123", "120363000000000000@g.us", "tg:42"]}
```

Chats are checked and written in their stored form. The change is kept in the database and replaces the value in
`wavelet.env`, also after a restart, until it is reset. Answers the settings, as `GET /api/settings`. This is not
offered over MCP: an assistant must not turn sending on for itself.

### `POST /api/settings/reset`

Goes back to the settings in `wavelet.env`. Body: `{}`. Answers the settings.

## Accounts

### `GET /api/accounts`

Every account, linked or linking:

| Field | Meaning |
|---|---|
| `account`, `network` | Its name and `whatsapp` or `telegram` |
| `linked`, `connected` | Linked to its network; connected right now |
| `device`, `push_name` | WhatsApp: this linked device's JID, and your profile name |
| `linking` | Linking has started and isn't finished |
| `pair_code` | WhatsApp: the code to type on the phone (Linked devices › Link with phone number) |
| `waiting_for_qr`, `qr` | WhatsApp: waiting for a QR scan; `qr` is the text to show as a QR code (renewed about every 20 seconds) |
| `pair_code_after`, `pair_paused` | WhatsApp is limiting pairing codes until then; Wavelet stopped asking (link again for a new code) |
| `login_url` | Telegram QR login: `tg://login?token=…`, to show as a QR code and scan in Telegram (Settings › Devices) |
| `waiting_for_code`, `code_sent_via` | Telegram is waiting for the login code it sent (by app or SMS) |
| `waiting_for_password`, `password_hint` | The account has a two-step verification password |
| `error` | Why the last login failed, or that the account was logged out elsewhere |
| `history` | Telegram: how far fetching older messages after the first login has got |

### `GET /api/accounts/{account}`

One account, as above. 404 if there is none.

### `POST /api/accounts`

Starts linking an account. Answers `{"ok": true, "account": "...", "status": { … }}`; poll
`GET /api/accounts/{account}` for what to do next.

| Body | Does |
|---|---|
| `{"phone": "447700900123"}` | WhatsApp, by pairing code: `pair_code` appears in the account's status within seconds |
| `{}` | WhatsApp, by QR code: account `new` shows `qr` (also drawn in Wavelet's log) |
| `{"network": "telegram", "phone": "447700900123"}` | Telegram, by login code: then `POST …/code` (and `…/password`) |
| `{"network": "telegram"}` | Telegram, by QR code: account `tg:new` shows `login_url`; it is renamed `tg:<number>` once logged in |

`"method"` is optional: `"qr"` always means a QR code, even with `PAIR_PHONE` set, and `"code"` insists on a `phone`.

409 if the number is already linked (use relink). 501 for Telegram when it isn't set up.

### `GET /api/accounts/{account}/qr`

The QR code the account is waiting for, as a PNG: what `qr` or `login_url` says, drawn. 404 when there is none to scan.
WhatsApp's changes every 20 to 60 seconds, Telegram's about every 30.

### `POST /api/accounts/{account}/cancel`

Stops linking an account. Body: `{}`. 409 if it is linked: then it is left alone (to log it out, `DELETE` it).

### `POST /api/accounts/{account}/code` and `/password`

Telegram logins: `{"code": "12345"}`, then, if `waiting_for_password`, `{"password": "..."}`. Each answers once
Telegram has checked it (400 with the reason if it is wrong). The password is never stored or logged.

### `POST /api/accounts/{account}/relink`

WhatsApp: logs this device out and links the same number again (new `pair_code`). Telegram: starts a new login.

### `DELETE /api/accounts/{account}`

Logs the account out of its network (it leaves the phone's Linked devices, or Telegram's Devices) and forgets it.
Its chats and messages are kept. `{"ok": true, "warning": "..."}`: `warning` says if the network couldn't be told.

Older forms still work: `POST /api/link` (as `POST /api/accounts`), `POST /api/relink` with `{"account": "..."}`.

## Chats

### `GET /api/chats`

Chats, most recently active first. Query: `account`, `network` (`whatsapp` or `telegram`), `q` (part of the name or
ID), `limit` (default 50, max 500).

```json
[{"account": "447700900123", "network": "whatsapp", "jid": "120363000000000000@g.us", "name": "Suppliers",
  "is_group": true, "last_message_at": "2026-12-21T08:59:00+02:00"}]
```

### `GET /api/chats/{chat}`

One chat. Query: `account`. 404 if Wavelet hasn't seen it; 409 if several accounts have it and none is given.

### `GET /api/chats/{chat}/messages`

The chat's messages, with the query of `GET /api/messages` (`limit`, `order`, `after`, `before`, `q`, `account`).

### `GET /api/chats/{chat}/export`

Every stored message of the chat, oldest first, as a file to save. Query: `account`, and `format`:

| `format` | Gives |
|---|---|
| `json` (default) | `{"chat": { … }, "messages": [ … ]}` |
| `jsonl` | The chat on the first line, then one message per line |
| `text` | A line per message: `[2026-12-21 09:00] Nesreen: see you at 5`, with `<image>`, `<voice>` and transcripts |

The answer is streamed, so a long chat doesn't fill memory. Media files aren't included: download them with
`GET /api/messages/{chat}/{id}/media`.

### `POST /api/chats/{chat}/history`

Fetches messages older than the oldest one stored. Body: `{"count": 50, "account": "..."}` (count: default 50, at
most 1000).

- **Telegram** fetches them at once: `200 {"account": "tg:…", "chat": "tg:42", "fetched": 50}` (fewer at the
  start of the chat).
- **WhatsApp** asks your phone, which must be online, for up to 50; they arrive a little later and are stored
  then: `202 {"account": "…", "chat": "…", "fetched": 0, "requested": 50}`. Ask again for more. It needs at least
  one stored message of the chat to start from.

## Messages

### `GET /api/messages`

Query: `account`, `network`, `chat`, `after`, `before` (times), `q` (in the text, caption or transcript; case is
ignored, on SQLite for Latin letters only), `limit` (default 100, max 1000), `order=newest` (else oldest first). To page through a chat, use `after`
with the last message's time, or the export.

```json
{"account": "447700900123", "network": "whatsapp", "chat_jid": "120363000000000000@g.us", "id": "AC23BF…",
 "sender": "1300045…@lid", "sender_name": "Supplier", "from_me": false, "timestamp": "2026-12-17T20:24:47+02:00",
 "kind": "image", "text": "Winter pyjama set, sizes L and XL, 500", "media_type": "image", "mimetype": "image/jpeg",
 "file_name": "", "file_length": 48213, "album_parent": "AC85E1…", "quoted_id": "", "forwarded": false,
 "edited": false, "deleted": false, "media_path": "120363000000000000@g.us/AC23BF….jpg", "transcript": ""}
```

Empty and false fields are left out. `kind`: `text`, `image`, `video`, `audio`, `voice`, `document`, `sticker`,
`album`, `contact`, `location`, `poll` or `other:<field>`. `media_path` is set once the file is downloaded (inside
the media folder). `album_parent` links the photos of one album. `deleted` messages keep their text.

### `GET /api/messages/{chat}/{id}`

One message. Query: `account`. 404 if there is none.

### `GET /api/messages/{chat}/{id}/media`

The media file itself, downloaded first if it isn't yet: an image can go straight into an `<img>`. It has the
message's content type and file name, and supports `Range` (for audio and video players). Query: `account`,
`download=1` to save it rather than show it.

### `POST /api/download`

Downloads a message's media into the media folder. Body: `{"chat": "...", "id": "...", "account": "..."}`. Answers
`{"success": true, "path": "..."}`, the file's path as the computer running Docker sees it (`HOST_MEDIA_DIR`).

### `POST /api/transcribe`

A voice note's or audio file's text, transcribed first if it isn't yet (it can take a while for a long recording).
Body as `POST /api/download`. `{"success": true, "text": "..."}`; `(no speech)` when there was nothing to
transcribe. 501 when `TRANSCRIBE_URL` isn't set.

### `POST /api/send`

Sends a text message. Body: `{"to": "...", "text": "...", "account": "..."}`. `to` is a WhatsApp number or JID, or a
Telegram `tg:` chat: any person or group. 403 while Wavelet is read-only. `account` is needed when several accounts are linked on
that network. `{"success": true, "id": "...", "account": "..."}`. Older names `recipient` and `message` also work.

## Examples

Link a number and wait for the code:

```sh
curl -X POST -H "Content-Type: application/json" -d '{"phone":"447700900123"}' http://127.0.0.1:8780/api/accounts
curl http://127.0.0.1:8780/api/accounts/447700900123          # pair_code appears within seconds
```

Save a whole group as text, and one photo:

```sh
curl -o suppliers.txt "http://127.0.0.1:8780/api/chats/120363000000000000@g.us/export?format=text"
curl -o photo.jpg "http://127.0.0.1:8780/api/messages/120363000000000000@g.us/AC23BF/media"
```

Fetch 200 older messages of a Telegram chat, then make Wavelet read-only:

```sh
curl -X POST -H "Content-Type: application/json" -d '{"count":200}' http://127.0.0.1:8780/api/chats/tg:42/history
curl -X PATCH -H "Content-Type: application/json" -d '{"read_only":true}' http://127.0.0.1:8780/api/settings
```
