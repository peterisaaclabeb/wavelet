# Changelog

What changed in each release. Versions follow [Semantic Versioning](https://semver.org); until 1.0, a minor version
(0.x) may change settings or the API, and says so here.

## Unreleased

- **New: `wavelet login`**, an easier way to link an account. It opens a page on your own computer
  (`http://127.0.0.1:8780/login`) where you choose WhatsApp or Telegram, and a QR code or a text code. `--qr`, `--code`
  and `--telegram` skip the choices; `--terminal` does it without the page. In Docker it shows the page's address to open.
  - `wavelet link` is now the same command, so it opens the page too. Scripts that answer its questions work as before.
  - With `API_TOKEN` set, open the page with `wavelet login`: its address holds a key that only links accounts, for 15
    minutes.
  - API: `GET /api/accounts/{account}/qr`, `POST /api/accounts/{account}/cancel`, and `method` in `POST /api/accounts`.
- WhatsApp: the QR code in the API (`qr`) stopped working after a minute, because it wasn't renewed.

## 0.2.0

- **Changed: Wavelet can now send to any chat by default.** `SEND_ALLOW`, the list of chats it could send to, is gone.
  `READ_ONLY=true` turns sending off completely.
  - **Upgrading:** if your settings still have `SEND_ALLOW` (even empty), or you changed that list over the API, Wavelet
    starts read-only until you set `READ_ONLY=false` or `READ_ONLY=true`. If neither is the case, sending is now on: set
    `READ_ONLY=true` first if you don't want that.
  - API: `read_only` replaces `send_allow` in `/api/settings`, and `send_allowed_chats` in `/api/status`.
- Sending to a WhatsApp status, broadcast list or channel is refused: only people and groups.
- WhatsApp: when a photo or file is no longer on WhatsApp's servers, Wavelet asks your phone to upload it again. The
  phone must be online and still have it.
- Windows, installed without Docker: Wavelet never started if the data folder's path has a space (such as a user name
  with one), upgrading left the old version running, and it didn't start again after a crash.

## 0.1.1

- Wavelet is now listed in the official MCP Registry, as `io.github.peterisaaclabeb/wavelet`.
- Binaries for Linux, macOS and Windows on the Releases page (building them failed for 0.1.0).

## 0.1.0

First public release.

### WhatsApp
- Links as a companion device (pairing code or QR), and keeps every message, caption and media reference in
  PostgreSQL or SQLite, including the history WhatsApp sends when you link.
- Several accounts (phone numbers) at once, each with its own chats.
- Edits and deletes are recorded; albums are grouped; media is downloaded on request or automatically for chosen
  chats (`AUTO_DOWNLOAD_CHATS`).
- Sending, only to the chats listed in `SEND_ALLOW`.

### Telegram (beta)
- Logs in as your own account by QR code or login code, with the two-step password.
- Stores new messages, edits and deletes as they arrive, and catches up after a restart. Broadcast channels are
  kept only with `TELEGRAM_CHANNELS=true`.
- After the first login, fetches the latest `TELEGRAM_HISTORY` (200) messages of each chat, with the chats' names.
- Refreshes chat names at every login; deleted accounts show as "Deleted Account", as in Telegram's apps.
- Carries on where it stopped if Wavelet restarts during the history fetch; chats with no stored messages (only
  "joined Telegram" and the like) are not listed; messages you forwarded to Saved Messages count as yours.
- Chat IDs follow Telegram's Bot API numbering exactly: a channel is `tg:-100` and its 10-digit ID, and a basic
  group whose ID starts with 100 is no longer mistaken for a channel.
- Downloads media on request (or on arrival with `AUTO_DOWNLOAD_CHATS`), refreshing expired file references.
- Sends text to `tg:` chats listed in `SEND_ALLOW`.
- The installers can set it up (they check the API ID and hash), and the MCP tools describe `tg:` chats.

### Voice notes
- Optional transcription on your own machine with whisper.cpp (a `whisper` service in `compose.yaml`; the installers
  offer it): new voice notes are transcribed as they arrive, others on request (`transcribe` MCP tool,
  `POST /api/transcribe`). Transcripts are stored and searchable. Voice notes have their own kind, `voice`.
- Any OpenAI-compatible transcription endpoint can be used instead.

### Everything else
- HTTP API (`/api`), MCP server (`/mcp`) and the `wavelet` command line.
- `wavelet mcp` serves MCP over stdin/stdout, for clients that start their servers as programs.
- The HTTP API covers everything: one chat or message, a message's media file itself
  (`GET /api/messages/{chat}/{id}/media`), a whole chat as JSON, JSON lines or text (`GET /api/chats/{chat}/export`),
  older history on request (`POST /api/chats/{chat}/history`; also the `fetch_older_messages` MCP tool), the QR code
  of a WhatsApp link in progress (`qr`), and `SEND_ALLOW` and `AUTO_DOWNLOAD_CHATS` changed while running
  (`PATCH /api/settings`, kept until reset; not over MCP). Full reference: [docs/api.md](https://github.com/peterisaaclabeb/wavelet/blob/master/docs/api.md).
- Installers for Linux, macOS and Windows (Docker with SQLite or PostgreSQL, or a native service).
- Release binaries and a multi-arch Docker image on ghcr.io.

### Fixed since the first `:edge` images
- WhatsApp media downloads failed with "invalid media hmac" on Docker Desktop for Windows (the media folder's
  bind mount served stale reads). Download errors now say whether WhatsApp deleted the file or it didn't verify.
- Two Telegram accounts could share each other's media file and transcript for a message with the same ID in
  the same chat. Telegram media now goes in `media/<account>/<chat>/`.
- The CLI printed an empty status for a wrong `API_TOKEN` (it now says so), and sending to a number written
  with spaces or dashes (`+44 7700 900-123`) was refused.
- The HTTP API answered 400 for most failures. It now says what went wrong by status: 404 (no such account,
  message or file), 403 (not in `SEND_ALLOW`), 409 (already linked, or an ID that matches several messages), 501
  (Telegram or transcription not set up), 503 (not connected right now).
- A second copy started by mistake connected to the accounts before noticing that its port was taken.
