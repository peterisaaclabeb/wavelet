# Wavelet code review and refactor plan (2026-12-21)

An independent, read-only review of every Go file (6,888 lines). `go vet` was clean, and `go test -race` passed with
58.5% coverage. This is the plan for the code-quality freeze: no new features until it is done.

## Verdict

- The code is small, readable line by line and carefully commented. The trouble is the structure: one `Connector`
  God object that both account types embed, so WhatsApp, Telegram, store, media, transcription and HTTP all reach
  into each other.
- One real data bug is confirmed: two Telegram accounts share and overwrite each other's media files and
  transcripts. Message lookups that don't name a chat can quietly return the wrong message.
- The bind-mount download fix works, but nothing guards that class of bug: the error wrapping that hid it is still
  there, there's no storage self-check, and the SQLite database (WAL) sits on the same kind of mount.
- The tests are good where they exist (Telegram login, history, store on both databases). The whole WhatsApp runtime
  path, the CLI, `main` and shutdown are at 0%.
- Target: about 8 small internal packages, split one commit at a time behind characterization tests.

## Target structure

```
cmd/wavelet/            main: run(ctx, cfg) error; picks server vs CLI. Wiring only.
internal/config/        Config struct + Load(args, getenv): env file, defaults, validation, warnings.
internal/core/          Shared types, no I/O: Message, Chat, queries, statuses, Network, account and chat IDs
                        (all the "tg:" logic), sentinel errors, the Account and Sink interfaces.
internal/store/         *Store, dialects, versioned migrations, Telegram tables.
internal/media/         Paths, host paths, scratch files outside MEDIA_DIR, atomic copy+rename,
                        per-key singleflight, storage self-check.
internal/transcribe/    whisper.cpp / OpenAI client and a bounded worker queue.
internal/connector/     Account registry, use cases (Send, Download, Transcribe, Link, Relink, Unlink, SubmitLogin,
                        Status, Settings), the single ingest pipeline, lifecycle (Run/Stop).
internal/whatsapp/      The WhatsApp account, pure message parsing, the pairing state machine.
internal/telegram/      The Telegram account, login, history, updates, send, the chat-ID codec.
internal/api/           HTTP handlers over a Service interface, middleware, legacy aliases, one error→status map.
internal/mcpserver/     MCP tools over the same Service.
internal/cli/           HTTP client for the commands.
```

Dependency direction: `cmd` wires everything. `api` and `mcpserver` depend on a `Service` interface, not on the
connector. `connector` depends on `core`, `store`, `media`, `transcribe`, never on `whatsapp` or `telegram` (`cmd`
registers them). Accounts depend on `core` and the narrow store interfaces they declare. `cli` depends on `core` only.

```go
type Account interface {
    Name() string; Network() Network; Status() AccountStatus; Linked() bool; Connected() bool
    Run(ctx context.Context) error // owns its goroutines; returns when ctx ends
    Relink(ctx context.Context) error
    Unlink(ctx context.Context) (warning string, err error)
    Send(ctx context.Context, chat ChatID, text string) (Sent, error) // the connector stores it
    FetchMedia(ctx context.Context, m *Message, scratch Scratch) error // scratch is never in MEDIA_DIR
}
type LoginSubmitter interface{ Submit(ctx context.Context, kind, value string) error } // Telegram

type Sink interface { // what accounts report; the connector implements it
    Message(ctx context.Context, m *Message, chat ChatInfo, live bool)
    Edited(ctx context.Context, account, chat, id, text string)
    Deleted(ctx context.Context, account, chat string, ids []string)
    Renamed(oldName, newName string)
    Linked(name string)
}
```

## Findings, most harmful first

| # | Finding | Status |
|---|---|---|
| F1 | Two Telegram accounts share media files and transcripts: Telegram message IDs repeat per account, but the media path is `<chat>/<id>` and `SetMediaPath`/`SetTranscript` update across accounts | confirmed |
| F2 | `GetMessage` without a chat picks an arbitrary match (`LIMIT 1`, no order); MCP and HTTP allow that | confirmed |
| F3 | The bind-mount bug class isn't guarded: every WhatsApp download error is reported as "WhatsApp may have deleted old media"; the scratch-file contract is implicit; no storage self-check; SQLite WAL on the same mount | confirmed / suspected (WAL) |
| F4 | Accounts embed `*Connector`, reach into the registry and config; HTTP type-switches on `*tgAccount` | confirmed |
| F5 | WhatsApp and Telegram duplicate ingest, send bookkeeping, linking and constructors; `tg:` string handling spread over 5 files | confirmed |
| F6 | Shutdown doesn't wait for accounts or close the DB; one unbounded goroutine per auto-downloaded message; sleeps and contexts that can't be cancelled | confirmed |
| F7 | Per-message mutex maps (`downloading`, `transcribing`) grow forever | confirmed |
| F8 | `Connector` has 24 fields and 23 methods over 5 files; `routes()` 200 lines, `main()` 137 lines | — |
| F9 | Store: SQL rewritten by string replacement (`q()`); case-insensitive search differs between databases for non-ASCII text; migrations by probing columns with swallowed errors; schema written twice | confirmed |
| F10 | Ignored store errors in event paths; rate-limit detected by `"429"` in error text; inconsistent HTTP status codes and error shapes | confirmed |
| F11 | Config read from env in 5 places, some at request time; `loadConfig` uses `os.Setenv`; globals | confirmed |
| F12 | Test hooks built into production types (`offline`, `testRPC`, `testDownload`, nil-defaulting) | — |
| F13 | `Link` check-then-act without a lock (two accounts for one number) | suspected |
| F14 | Telegram chat IDs: a basic group whose id starts with 100 is read as a channel | confirmed in code |
| F15 | CLI ignores HTTP status (a wrong token prints an empty status); handlers and MCP build store queries separately | confirmed |
| F16 | History progress stored as a growing CSV; history sync writes outside transactions; dropped transcription jobs never retried; Dockerfile `COPY *.go` breaks any package split | — |

## Test gaps

- 0%: the live WhatsApp path (`handle`, `saveEvent`, `send`, `fetchMedia`, pairing), Telegram `run`/reconnect,
  the CLI, `main`.
- Partial: `download` 81% (a WhatsApp download never succeeds in any test), `afterLive` 40%, `store.Init` 69%.
- To add, in order: downloads with a fake fetcher that truncates and re-reads like whatsmeow; multi-account
  regression tests (F1, F2); HTTP and MCP characterization tests on both databases with a fake account; store
  edge cases on both databases; WhatsApp event parsing without the network; the pairing state machine with a fake
  clock; lifecycle (Stop waits, bounded pools, one fetch per concurrent download); the Telegram ID codec; config
  and CLI tests.
- Unit tests can't reproduce Docker Desktop's stale reads. The startup self-check and a release-checklist step
  (download one WhatsApp photo on Docker Desktop for Windows) cover that.

## Refactor order

Each step is one commit with all checks passing. **[fix]** marks a deliberate behaviour change.

1. **[fix]** Bind-mount download fix with a test; classify WhatsApp download errors.
2. Dockerfile `COPY . .` and `.dockerignore`.
3. Test infrastructure: both databases, a fake account, characterization tests for every route and MCP tool.
4. **[fix]** F1: per-account media and transcripts for Telegram.
5. **[fix]** F2: ambiguous message lookups are an error.
6. **[fix]** CLI checks HTTP status codes.
7. `singleflight` instead of the mutex maps.
8. `internal/config`.
9. `internal/core`.
10. `internal/store`, then versioned migrations, then dialects instead of `q()`.
11. `internal/media` with the storage self-check.
12. `internal/transcribe` and a bounded auto-download pool.
13. One ingest pipeline (`Sink`) and send bookkeeping in the connector.
14. `Deps` instead of embedding `*Connector`; test hooks out of production types.
15. `internal/whatsapp` (parsing, pairing state machine, `IQError` 429 detection).
16. `internal/telegram` with the ID codec. **[fix]** The `-100` ambiguity, separately.
17. `internal/api` and `internal/mcpserver` over `Service`. **[fix]** One error→status mapping.
18. `cmd/wavelet` with an errgroup lifecycle and a `Stop` that waits and closes the DB.
19. `internal/cli` with tests.
20. Small cleanups: history-progress table, transactions for history sync, naming, transcription backfill.

Then: complete the HTTP API (media bytes, single chat and message, chat export, history on request, runtime
settings, full reference).

## Status at the end of 2026-12-21

Done, each in its own commit with every check passing on SQLite and PostgreSQL:

- Steps 1–9: the download fix, characterization tests of every route and tool, F1 (Telegram accounts' media and
  transcripts apart), F2 (ambiguous IDs are an error), the CLI fixes, singleflight.
- `internal/config`, `internal/core`, `internal/store` (+ `storetest`), `internal/media` (with the startup storage
  check), `internal/transcribe`, `internal/queue` (bounded auto-downloads and transcriptions), `internal/cli`.
- Store: dialect differences spelled out (no more string rewriting), upgrade checks and `GetState` report errors.
- One place stores what both networks receive and send; no test switches in production code.
- [fix] Telegram chat IDs read as numbers (a group whose ID starts with 100 was taken for a channel).
- WhatsApp rate limits told by error code; [fix] one error → status mapping in the API; ordered shutdown.
- The API completeness work, with [docs/api.md](../api.md); a coverage floor in CI.

Left, in order of value:

1. Accounts embed `*Connector`. Give them a narrow interface (store, received, sent, background) instead; that is
   what lets `internal/whatsapp` and `internal/telegram` (steps 15–16) and `internal/api` (17) move out of package
   main. The connector is already the only place that stores, so this is mostly mechanical now.
2. A pairing state machine with a fake clock (WhatsApp linking is the least tested code: about 40%).
3. Versioned migrations (`schema_migrations`). The upgrade checks now run from one ordered list and report errors,
   which removes the danger; a version table would make them cheaper to read.
4. Transactions around history sync batches; a transcription backfill for voice notes stored before
   `TRANSCRIBE_URL` was set.
