# Contributing to Wavelet

Thanks for helping. Bug reports, ideas and pull requests are all welcome.

## Reporting a bug or asking for a feature

Use the [issue forms](https://github.com/peterisaaclabeb/wavelet/issues/new/choose). Issues are public, so take
phone numbers, names and message text out of anything you paste. For a security problem, see [SECURITY.md](SECURITY.md)
instead.

## Working on the code

You need Go (the version in `go.mod`). Docker is optional.

```sh
go test ./...        # SQLite tests; set TEST_POSTGRES_URL to an empty database to run them on PostgreSQL too
go vet ./...
gofmt -l .           # should print nothing
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
```

CI runs the same checks, plus the race detector, on every push and pull request.

The code is small and flat:

| File | What it does |
|---|---|
| `main.go` | Startup and shutdown |
| `api.go`, `api_chats.go` | The HTTP API |
| `login_page.go`, `login.html`, `login.js` | The page `wavelet login` opens |
| `internal/config` | Settings |
| `account.go` | The `Account` interface and what all accounts share |
| `wa.go` | WhatsApp accounts (whatsmeow) |
| `tg.go`, `tg_updates.go` | Telegram accounts (gotd/td): login, then live messages |
| `internal/store` | The database (PostgreSQL or SQLite) |
| `mcp.go` | The MCP server |
| `internal/cli` | The `wavelet` command line |

Bigger changes have a design note in [docs/design](docs/design) first; open an issue to talk it through before
writing a lot of code.

## Pull requests

- Keep each one to one change, with tests for what it adds or fixes.
- Don't put real phone numbers or chat content in tests or docs: use made-up ones such as `447700900123` (a UK
  number reserved for fiction).
- Wavelet is for people's own accounts and their own messages. Features aimed at bulk or unsolicited messaging won't
  be merged: they break WhatsApp's and Telegram's rules and get accounts banned.

By contributing, you agree that your work is released under the [MIT License](LICENSE).
