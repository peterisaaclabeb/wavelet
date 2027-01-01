# Design: Telegram accounts in Wavelet

> `SEND_ALLOW`, mentioned below, was later replaced by `READ_ONLY` (see the changelog).

Status: agreed 2026-12-19. All seven steps (see "Order of work") are built. Tested by hand on a real account on
2026-12-21: login (with a login code), a restart during the history fetch (the session was kept), the history of 95
chats, chat names (deleted accounts are named "Deleted Account"), and sending to Saved Messages. Still to test by hand:
a new message arriving live and the QR login. Media downloads (a voice note and a sticker) work.

## Goal

A Telegram account can be linked next to the WhatsApp ones. Its private chats and groups land in the
same database, the same HTTP API, CLI and MCP tools work for it, and sending follows the same
`SEND_ALLOW` rule. A WhatsApp-only install keeps working with no new settings.

Out of scope for the first version: Telegram bots, secret chats (they live only on the phone and
another device can't read them), calls, stories, reactions, and sending media.

## 1. Kind of account: a user account, not a bot

A bot can only see chats it was added to and messages sent to it, so it can't read your existing chats.
Wavelet logs in as **you**, the way Telegram Desktop does. This is the Telegram version of a WhatsApp
linked device, and it shows up in Telegram under *Settings → Devices*.

Telegram makes every app that logs in as a user register for its own **API ID and API hash** at
my.telegram.org. Wavelet can't ship a shared pair: Telegram's terms forbid that, and a shared pair that
gets abused can get its users' accounts restricted. So each person who installs Wavelet gets their own
(a two-minute form) and sets:

| Setting | Meaning |
|---|---|
| `TELEGRAM_API_ID`, `TELEGRAM_API_HASH` | From my.telegram.org. Telegram stays switched off until both are set. |
| `TELEGRAM_HISTORY` | How many recent messages to fetch per chat right after linking. Default `200`, `0` = live messages only. |
| `TELEGRAM_CHANNELS` | `true` also stores broadcast channels. Default `false`, because a busy channel can be most of the database and is seldom useful to search. Groups and supergroups are always stored. |

## 2. Library: gotd/td

| | **gotd/td** (recommended) | TDLib (through a Go binding) |
|---|---|---|
| Language | Pure Go | A C++ library called through cgo |
| Build | `go build` as today; static Docker image; the Windows native install still needs only Go | Needs a C++ toolchain, or prebuilt TDLib for each OS and CPU; the image grows by about 30 MB; native Windows installs get much harder |
| Own storage | None: we store the login session and sync state ourselves, in our database | Keeps its own local database next to ours |
| Covers | Everything we need: QR and code login, two-step password, persistent updates with gap recovery, file download, flood-wait handling | Everything, and it's the official library |
| Risk | Smaller project, so we have to track MTProto layer updates | Heavier, but Telegram maintains it |

gotd keeps the single static binary that the installer and the native mode depend on, and it lets the
session live in PostgreSQL or SQLite with the rest of the data. TDLib's extra features (secret chats,
local caching) are things we don't need.

## 3. How a Telegram account fits the account model

**Account names must not collide.** Many people use the same phone number on WhatsApp and Telegram, so
the bare digits can't name both. Telegram accounts get a prefix:

- WhatsApp: `447700900456` (unchanged, so existing data, `SEND_ALLOW` and scripts keep working)
- Telegram: `tg:447700900456` (the phone number), or `tg:new` while a QR login is in progress

**Chat IDs are prefixed too.** WhatsApp chat IDs always contain `@`. Telegram chats use the familiar
Bot API numbering with a `tg:` prefix:

| Telegram chat | Stored as |
|---|---|
| Private chat with user 123 | `tg:123` |
| Basic group 456 | `tg:-456` |
| Supergroup or channel 1234567890 | `tg:-1001234567890` (−10¹² − ID) |

The two networks' IDs can never be equal, and a Telegram ID can be written into `SEND_ALLOW` exactly
as it's shown.

**Schema changes** (a migration like the one for accounts; the tables keep their `wa_` names, since
renaming them would gain nothing and cost a risky migration):

- Add `network text NOT NULL DEFAULT 'whatsapp'` to `wa_chats` and `wa_messages`. It can be worked out
  from the prefix, but a column keeps filters and indexes simple. The API and MCP get a `network` filter
  and a `network` field in the JSON.
- New `tg_sessions (account, data)`: gotd's login session (the auth key).
- New `tg_state (account, pts, qts, date, seq)` and `tg_channel_state (account, channel, pts)`: where
  syncing left off, so a restart catches up on what it missed instead of losing it.
- New `tg_peers (account, peer, access_hash)`: Telegram needs a per-account "access hash" to send to a
  user or a channel, or to read their history. It comes with every update, and we save it.

A login session is as powerful as a password, which is why it goes in the database next to the
WhatsApp keys that already live there. Backups, and the `DATABASE_URL` permissions, cover both.

## 4. Code structure

The first step is a refactor that changes no behaviour. It puts WhatsApp behind an interface so that
Telegram becomes a second implementation instead of a branch in every function:

```go
type Account interface {
    Name() string            // "447700900456", "tg:447700900456"
    Network() string         // "whatsapp", "telegram"
    Status() AccountStatus
    Send(ctx context.Context, chat, text string) (Message, error)
    Download(ctx context.Context, m Message) (path string, err error)
    Relink() error
    Unlink(ctx context.Context) (warning string, err error)
    Close()
}
```

`Connector` keeps the shared parts it has now (store, media folder, `SEND_ALLOW`, auto-download) and a
list of `Account`s. `wa.go` becomes the WhatsApp account; the new `tg.go` (with `tg_store.go` for the
gotd session and state storage) is the Telegram one. Routes, the CLI and MCP talk only to the interface.
`AccountStatus` gets `network`, plus `waiting_for_code` and `waiting_for_password` for Telegram.

## 5. Linking a Telegram account

There are two ways in. Both end with the account linked and syncing.

**QR code (the default, like WhatsApp):**

1. `wavelet link --telegram` calls `POST /api/accounts {"network":"telegram"}`.
2. The account `tg:new` shows a `tg://login?token=…` link, which the CLI prints as a QR code. The link
   is renewed about every 30 seconds.
3. You scan it in Telegram on your phone: *Settings → Devices → Link Desktop Device*.
4. If the account has a two-step password, the status becomes `waiting_for_password` and the CLI asks
   for it (step 3 of the code flow below).
5. The account is renamed to `tg:<phone>`.

**Login code (for when you can't scan):**

1. `wavelet link --telegram +447700900456` calls `POST /api/accounts {"network":"telegram","phone":"…"}`.
   Telegram sends a code inside the Telegram app (or by SMS), and the status becomes `waiting_for_code`.
2. The CLI asks for the code and sends it with `POST /api/accounts/tg:…/code {"code":"…"}`.
3. If there is a two-step password, the status becomes `waiting_for_password` and the CLI sends
   `POST /api/accounts/tg:…/password {"password":"…"}`.

The password is used once to finish logging in. It is never stored, logged or included in any status.
The API only listens on 127.0.0.1 by default, and these endpoints need the API token when one is set.
Like WhatsApp linking, logging in stays out of MCP, so Claude never handles a code or a password.

Unlinking calls `auth.logOut`, which removes the device from your Telegram, then deletes the session
row. Messages are kept, as with WhatsApp.

## 6. Receiving and syncing

- **History.** WhatsApp pushes your history when you link; Telegram doesn't. After linking, Wavelet
  lists your chats (`messages.getDialogs`) and fetches the latest `TELEGRAM_HISTORY` messages from each,
  slowly, in the background. `/api/accounts` shows how far it has got.
- **Live messages** use gotd's updates manager, with the state stored in `tg_state` and
  `tg_channel_state`. After a restart or a network drop it asks Telegram for what it missed
  (`updates.getDifference`), so nothing is lost while Wavelet was down.
- **Edits** (`updateEditMessage`, `updateEditChannelMessage`) use the existing `EditMessage`.
- **Deletes.** In supergroups and channels the delete update names the chat. In private chats and basic
  groups it carries only message IDs, which are unique per account there, so the store gets
  `DeleteMessagesByID(account, ids)`, limited to the chats that aren't channels.
- **Names** of users and chats come with every update and fill `wa_chats`, the way WhatsApp push names
  do today.
- **Media** (photos, documents, voice, video) is stored as a reference and downloaded when asked
  (`upload.getFile` through gotd's downloader) into the same media folder. `AUTO_DOWNLOAD_CHATS` works
  the same way. Photos sent together as an album share `album_parent` (Telegram's `grouped_id`).
- **Rate limits.** gotd's flood-wait middleware waits out `FLOOD_WAIT_n` errors instead of retrying
  in a tight loop. Fetching history uses a small delay between requests, because aggressive scraping by
  a brand-new API ID is the most common reason Telegram restricts an account.

## 7. Sending

`POST /api/send {"account":"tg:…","to":"tg:123","text":"…"}` and the MCP `send_message` tool work as
they do now, using `messages.sendMessage` with the peer's saved access hash. The `SEND_ALLOW` check
happens before the account is chosen, exactly as for WhatsApp. The sent message is saved straight away
with the ID Telegram returns.

## 8. Installer and docs

- Both installers ask "Set up Telegram too? (needs an API ID from my.telegram.org)" and check that the
  ID is a number and the hash is 32 hex characters.
- In the README: a Telegram section (getting the API ID, the two link flows, the channels setting),
  `tg:` names in the account and chat tables, and the new settings.

## 9. Testing

- **Unit tests:** turning Telegram updates into rows (message, edit, both kinds of delete, album,
  media), the ID numbering, and name collisions between `201…` and `tg:201…`.
- **The login state machine,** driven by a fake auth client: code, then password, then linked; a wrong
  code; a QR token that expires.
- **gotd's in-memory test server** (`tgtest`) for a session that is saved, then restored after a
  restart.
- **The migration** test from the accounts change, extended with the `network` column, on SQLite and
  PostgreSQL.
- **By hand:** link your own Telegram with QR and with a code, restart while messages arrive (they must
  all appear), then unlink.

## 10. Order of work

Each step is its own commit, and every one leaves the WhatsApp side working:

1. Refactor: the `Account` interface, and WhatsApp moved behind it. No behaviour change, and the
   existing tests pass.
2. Schema: the `network` column and the `tg_*` tables, with the migration and its tests.
3. Telegram login (QR, code, password), with the session kept in the database, plus the API and CLI.
4. Live messages, edits and deletes, with catch-up after a restart.
5. History fetch after linking, plus names.
6. Media download and sending.
7. Installer, README and MCP descriptions.

## Open questions

1. Should QR be the default way to link, with the code as the fallback?
2. Should broadcast channels be left out by default (`TELEGRAM_CHANNELS=false`)?
3. Is 200 messages per chat the right starting history, or do you want none, or more?
4. Is `tg:` as the prefix for account and chat names fine, or would you rather have `telegram:`?
