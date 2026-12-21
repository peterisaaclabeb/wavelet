// wavelet: our own WhatsApp connector. It links to WhatsApp as a linked device (like WhatsApp Web),
// keeps every message (with captions and album links) in PostgreSQL or SQLite, downloads media on request, and offers
// an HTTP API (/api/...) and an MCP server (/mcp) for Claude.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

var dbName string

// version is set at build time (-ldflags "-X main.version=1.2.0").
var version = "dev"

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

// loadConfig reads settings from a file of KEY=value lines (like wavelet.env) for installs without Docker:
// the file named by --config, else WAVELET_CONFIG, else ~/.wavelet/wavelet.env when it exists. Variables already
// set in the environment win. It returns the arguments without --config.
func loadConfig(args []string) ([]string, error) {
	path, explicit := os.Getenv("WAVELET_CONFIG"), os.Getenv("WAVELET_CONFIG") != ""
	var rest []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--config" && i+1 < len(args):
			path, explicit = args[i+1], true
			i++
		case strings.HasPrefix(args[i], "--config="):
			path, explicit = strings.TrimPrefix(args[i], "--config="), true
		default:
			rest = append(rest, args[i])
		}
	}
	if path == "" {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, ".wavelet", "wavelet.env")
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if explicit {
			return nil, fmt.Errorf("reading settings: %w", err)
		}
		return rest, nil // no file: settings come from the environment (Docker)
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "\ufeff"))
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		k, v = strings.TrimSpace(strings.TrimPrefix(k, "export ")), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
	return rest, nil
}

func set(list string) map[string]bool {
	m := map[string]bool{}
	for _, s := range strings.Split(list, ",") {
		if s = strings.TrimSpace(s); s != "" {
			m[s] = true
		}
	}
	return m
}

func main() {
	args, err := loadConfig(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if runCLI(args) {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := waLog.Stdout("wavelet", env("LOG_LEVEL", "INFO"), false)

	sqlDB, dialect, err := OpenDatabase(os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Errorf("database: %v", err)
		os.Exit(1)
	}
	st := &Store{db: sqlDB, sqlite: dialect == "sqlite3"}
	dbName = map[string]string{"postgres": "PostgreSQL", "sqlite3": "SQLite"}[dialect]
	container := sqlstore.NewWithDB(sqlDB, dialect, waLog.Stdout("store", "WARN", false))
	if err := container.Upgrade(ctx); err != nil {
		log.Errorf("whatsmeow store: %v", err)
		os.Exit(1)
	}
	log.Infof("Database: %s", dbName)
	devices, err := container.GetAllDevices(ctx)
	if err != nil {
		log.Errorf("whatsmeow devices: %v", err)
		os.Exit(1)
	}
	legacy := "" // older versions had one account: their chats belong to it
	if len(devices) == 1 {
		legacy = devices[0].ID.User
	}
	if err := st.Init(ctx, legacy); err != nil {
		log.Errorf("database schema: %v", err)
		os.Exit(1)
	}
	if legacy != "" {
		if err := st.AdoptOrphans(ctx, legacy); err != nil {
			log.Warnf("giving older chats to %s: %v", legacy, err)
		}
	}
	// The name WhatsApp shows under Linked devices (set when the device links).
	store.DeviceProps.Os = proto.String(env("DEVICE_NAME", "Wavelet"))
	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()

	conn := &Connector{
		base: ctx, container: container, clientLog: waLog.Stdout("client", "WARN", false), store: st, log: log,
		mediaDir:     env("MEDIA_DIR", "/data/media"),
		hostMediaDir: os.Getenv("HOST_MEDIA_DIR"),
		sendAllow:    set(os.Getenv("SEND_ALLOW")),
		autoDownload: set(os.Getenv("AUTO_DOWNLOAD_CHATS")),
		defaultPhone: accountName(os.Getenv("PAIR_PHONE")),
	}
	if conn.tgAPIID, conn.tgAPIHash, err = telegramConfig(os.Getenv("TELEGRAM_API_ID"), os.Getenv("TELEGRAM_API_HASH")); err != nil {
		log.Errorf("Telegram stays off: %v", err)
	}
	conn.tgChannels, _ = strconv.ParseBool(os.Getenv("TELEGRAM_CHANNELS"))
	conn.tgHistory = 200
	if v := strings.TrimSpace(os.Getenv("TELEGRAM_HISTORY")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			conn.tgHistory = n
		} else {
			log.Warnf("TELEGRAM_HISTORY must be a number of messages: using 200")
		}
	}
	conn.transcriber = newTranscriber(os.Getenv("TRANSCRIBE_URL"), os.Getenv("TRANSCRIBE_MODEL"),
		os.Getenv("TRANSCRIBE_API_KEY"), os.Getenv("TRANSCRIBE_LANGUAGE"))
	conn.transcribeAuto = true
	if v := strings.TrimSpace(os.Getenv("TRANSCRIBE_AUTO")); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			conn.transcribeAuto = b
		} else {
			log.Warnf("TRANSCRIBE_AUTO must be true or false: using true")
		}
	}
	if conn.transcriber != nil {
		conn.transcribeQueue = make(chan transcribeJob, 500)
		go conn.runTranscriptions(ctx)
	}
	tgNames, err := st.TGAccounts(ctx)
	if err != nil {
		log.Errorf("Telegram accounts: %v", err)
		os.Exit(1)
	}
	tgLinked := 0
	for _, name := range tgNames {
		switch {
		case name == tgNewKey: // a QR login that never finished
			_ = st.DeleteTGAccount(ctx, name)
		case conn.tgAPIID == 0:
			log.Warnf("%s is saved, but Telegram is off (set TELEGRAM_API_ID and TELEGRAM_API_HASH)", name)
		default:
			a := conn.addTelegram(name)
			a.saved = true
			go a.run()
			tgLinked++
		}
	}
	for _, d := range devices {
		go conn.addWhatsApp(d, "").connect()
	}
	if len(devices) == 0 {
		// Nothing linked yet: show a QR code in the logs. Pairing codes start with `wavelet link`.
		go conn.addWhatsApp(container.NewDevice(), newAccountKey).linkLoop(false)
	}
	log.Infof("Linked accounts: %d WhatsApp, %d Telegram", len(devices), tgLinked)
	if conn.tgAPIID != 0 {
		log.Infof("Telegram is on (link an account: wavelet link --telegram)")
	}
	if conn.transcriber != nil {
		when := "new voice notes as they arrive, and others on request"
		if !conn.transcribeAuto {
			when = "voice notes on request"
		}
		log.Infof("Transcribing %s (%s)", when, conn.transcriber.url)
	}

	srv := &http.Server{Addr: env("LISTEN", ":8780"), Handler: protect(routes(conn)), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Infof("Listening on %s (HTTP API /api, MCP /mcp)", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Errorf("http: %v", err)
			stop()
		}
	}()

	<-ctx.Done()
	log.Infof("Shutting down")
	shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shut)
	for _, a := range conn.Accounts() {
		a.stop()
	}
}

// ---------- HTTP API ----------

// protect guards the API against web pages in the user's browser (cross-site requests and DNS rebinding):
// browsers' cross-origin requests are refused, the Host must be local (or in ALLOWED_HOSTS), POSTs must be JSON,
// and API_TOKEN, when set, is required as "Authorization: Bearer <token>".
func protect(h http.Handler) http.Handler {
	hosts := set("localhost,127.0.0.1,::1," + os.Getenv("ALLOWED_HOSTS"))
	token := os.Getenv("API_TOKEN")
	cop := http.NewCrossOriginProtection()
	return cop.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !hosts[strings.Trim(host, "[]")] {
			writeJSON(w, 403, map[string]string{"error": "host not allowed (set ALLOWED_HOSTS)"})
			return
		}
		if token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			writeJSON(w, 401, map[string]string{"error": "missing or wrong API token"})
			return
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/") &&
			!strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			writeJSON(w, 415, map[string]string{"error": "send JSON with Content-Type: application/json"})
			return
		}
		h.ServeHTTP(w, r)
	}))
}

func routes(c *Connector) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "version": version})
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, c.Status())
	})
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, c.Settings())
	})

	// ----- accounts (service management) -----
	mux.HandleFunc("GET /api/accounts", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, c.Status().Accounts)
	})
	mux.HandleFunc("GET /api/accounts/{account}", func(w http.ResponseWriter, r *http.Request) {
		a, err := c.Account(r.PathValue("account"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, a.Status())
	})
	// Link a new account. Body: {"phone": "447700900123"} (optional; without it a QR code is shown in the logs).
	// {"network": "telegram"} logs in to Telegram: by QR code, or with a login code when a phone is given.
	link := func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Phone   string `json:"phone"`
			Network string `json:"network"`
		}
		if !readJSON(w, r, &b) {
			return
		}
		var a Account
		var err error
		switch {
		case b.Network == netTelegram || (b.Network == "" && networkOf(accountName(b.Phone)) == netTelegram):
			a, err = c.LinkTelegram(b.Phone)
		case b.Network == "" || b.Network == netWhatsApp:
			a, err = c.Link(b.Phone)
		default:
			err = fmt.Errorf("unknown network %q (whatsapp or telegram)", b.Network)
		}
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "account": a.Name(), "status": a.Status()})
	}
	mux.HandleFunc("POST /api/accounts", link)
	mux.HandleFunc("POST /api/link", link) // older name
	relink := func(w http.ResponseWriter, r *http.Request, name string) {
		a, err := c.Account(name)
		if err != nil {
			writeError(w, err)
			return
		}
		if err := a.Relink(r.Context()); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "account": a.Name()})
	}
	mux.HandleFunc("POST /api/accounts/{account}/relink", func(w http.ResponseWriter, r *http.Request) {
		relink(w, r, r.PathValue("account"))
	})
	// Older form. Body: {"account": "..."} (optional with one account); "phone" is read the same way.
	mux.HandleFunc("POST /api/relink", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Account string `json:"account"`
			Phone   string `json:"phone"`
		}
		if !readJSON(w, r, &b) {
			return
		}
		relink(w, r, first(b.Account, b.Phone))
	})
	// Telegram login: the code Telegram sent, then the two-step password if the account has one.
	// Body: {"code": "12345"} or {"password": "..."}. The password is never stored or logged.
	submit := func(kind string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var b struct {
				Code     string `json:"code"`
				Password string `json:"password"`
			}
			if !readJSON(w, r, &b) {
				return
			}
			a, err := c.Account(r.PathValue("account"))
			if err != nil {
				writeError(w, err)
				return
			}
			t, ok := a.(*tgAccount)
			if !ok {
				writeJSON(w, 400, map[string]string{"error": a.Name() + " is a WhatsApp account: only Telegram logins take a " + kind})
				return
			}
			if err := t.Submit(r.Context(), kind, first(b.Code, b.Password)); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true, "account": t.Name(), "status": t.Status()})
		}
	}
	mux.HandleFunc("POST /api/accounts/{account}/code", submit("code"))
	mux.HandleFunc("POST /api/accounts/{account}/password", submit("password"))
	// Unlink: logs the account out of its network; its chats and messages are kept.
	mux.HandleFunc("DELETE /api/accounts/{account}", func(w http.ResponseWriter, r *http.Request) {
		warning, err := c.Unlink(r.Context(), r.PathValue("account"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "warning": warning})
	})

	// ----- messages -----
	mux.HandleFunc("GET /api/chats", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		chats, err := c.store.ListChats(r.Context(), ChatQuery{Account: accountName(q.Get("account")), Network: q.Get("network"),
			Search: q.Get("q"), Limit: limit})
		reply(w, chats, err)
	})
	mux.HandleFunc("GET /api/messages", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mq := MessageQuery{Account: accountName(q.Get("account")), Network: q.Get("network"), Chat: q.Get("chat"), Search: q.Get("q"), Newest: q.Get("order") == "newest"}
		mq.Limit, _ = strconv.Atoi(q.Get("limit"))
		var err error
		if mq.After, err = parseTime(q.Get("after")); err == nil {
			mq.Before, err = parseTime(q.Get("before"))
		}
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		msgs, err := c.store.ListMessages(r.Context(), mq)
		reply(w, msgs, err)
	})
	// Body: {"chat": "...", "id": "...", "account": "..."}; the old bridge's {"chat_jid", "message_id"} also works.
	mux.HandleFunc("POST /api/download", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Account   string `json:"account"`
			Chat      string `json:"chat"`
			ID        string `json:"id"`
			ChatJID   string `json:"chat_jid"`
			MessageID string `json:"message_id"`
		}
		if !readJSON(w, r, &b) {
			return
		}
		path, err := c.Download(r.Context(), b.Account, first(b.Chat, b.ChatJID), first(b.ID, b.MessageID))
		if err != nil {
			writeJSON(w, 400, map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "path": path})
	})
	// Body: {"chat": "...", "id": "...", "account": "..."}: a voice note's text (transcribed first if needed).
	mux.HandleFunc("POST /api/transcribe", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Account string `json:"account"`
			Chat    string `json:"chat"`
			ID      string `json:"id"`
		}
		if !readJSON(w, r, &b) {
			return
		}
		text, err := c.Transcribe(r.Context(), b.Account, b.Chat, b.ID)
		if err != nil {
			writeJSON(w, 400, map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "text": text})
	})
	// Body: {"to": "...", "text": "...", "account": "..."} (account: optional with one linked account);
	// the old {"recipient", "message"} also works.
	mux.HandleFunc("POST /api/send", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Account   string `json:"account"`
			To        string `json:"to"`
			Text      string `json:"text"`
			Recipient string `json:"recipient"`
			Message   string `json:"message"`
		}
		if !readJSON(w, r, &b) {
			return
		}
		m, err := c.Send(r.Context(), b.Account, first(b.To, b.Recipient), first(b.Text, b.Message))
		if err != nil {
			writeJSON(w, 400, map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "id": m.ID, "account": m.Account})
	})
	mux.Handle("/mcp", mcpHandler(c))
	return mux
}

// writeError answers 404 for an unknown account and 400 for other mistakes.
func writeError(w http.ResponseWriter, err error) {
	code := 400
	if errors.Is(err, errNoAccount) {
		code = 404
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// AccountStatus is one account as the API shows it.
type AccountStatus struct {
	Account    string `json:"account"`          // its name: the phone number ("new" while linking a WhatsApp QR code; "tg:…" on Telegram)
	Network    string `json:"network"`          // "whatsapp" or "telegram"
	Device     string `json:"device,omitempty"` // this linked device's JID (number:device@s.whatsapp.net)
	PushName   string `json:"push_name,omitempty"`
	Connected  bool   `json:"connected"`
	Linked     bool   `json:"linked"`
	Linking    bool   `json:"linking,omitempty"`
	PairCode   string `json:"pair_code,omitempty"`
	WaitingQR  bool   `json:"waiting_for_qr,omitempty"`
	PairRetry  string `json:"pair_code_after,omitempty"` // WhatsApp is limiting pairing codes until this time
	PairPaused bool   `json:"pair_paused,omitempty"`     // stopped asking for codes; run `wavelet link` to get one

	// Telegram login
	LoginURL        string `json:"login_url,omitempty"` // tg://login?token=… to show as a QR code (renewed about every 30 s)
	WaitingCode     bool   `json:"waiting_for_code,omitempty"`
	CodeSentVia     string `json:"code_sent_via,omitempty"`
	WaitingPassword bool   `json:"waiting_for_password,omitempty"` // the account has a two-step verification password
	PasswordHint    string `json:"password_hint,omitempty"`
	Error           string `json:"error,omitempty"`   // why the last login failed, or that the account was logged out
	History         string `json:"history,omitempty"` // Telegram: how far fetching older messages has got
}

type Status struct {
	Connected  bool            `json:"connected"` // every linked account is connected (and at least one is linked)
	Linked     bool            `json:"linked"`    // at least one account is linked
	Accounts   []AccountStatus `json:"accounts"`
	Database   string          `json:"database"`
	SendAllow  int             `json:"send_allowed_chats"`
	AutoChats  int             `json:"auto_download_chats"`
	Version    string          `json:"version"`
	ServerTime string          `json:"server_time"`
}

func (c *Connector) Status() Status {
	s := Status{Accounts: []AccountStatus{}, Database: dbName, SendAllow: len(c.sendAllow), AutoChats: len(c.autoDownload),
		Version: version, ServerTime: time.Now().Format(time.RFC3339)}
	allUp := true
	for _, a := range c.Accounts() {
		as := a.Status()
		s.Accounts = append(s.Accounts, as)
		if as.Linked {
			s.Linked = true
			allUp = allUp && as.Connected
		}
	}
	s.Connected = s.Linked && allUp
	return s
}

// Settings shows the configuration in effect (never the API token or database password).
type Settings struct {
	Database          string   `json:"database"`
	DeviceName        string   `json:"device_name"`
	SendAllow         []string `json:"send_allow"`
	AutoDownloadChats []string `json:"auto_download_chats"`
	MediaDir          string   `json:"media_dir"`
	TokenRequired     bool     `json:"api_token_required"`
	Telegram          bool     `json:"telegram"`   // TELEGRAM_API_ID and TELEGRAM_API_HASH are set
	Transcribe        string   `json:"transcribe"` // "auto", "on request" or "off"
}

func (c *Connector) Settings() Settings {
	keys := func(m map[string]bool) []string {
		out := []string{}
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	media := c.hostMediaDir
	if media == "" {
		media = c.mediaDir
	}
	return Settings{Database: dbName, DeviceName: env("DEVICE_NAME", "Wavelet"), SendAllow: keys(c.sendAllow),
		AutoDownloadChats: keys(c.autoDownload), MediaDir: media, TokenRequired: os.Getenv("API_TOKEN") != "", Telegram: c.tgAPIID != 0,
		Transcribe: c.transcribeMode()}
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func parseTime(s string) (*time.Time, error) {
	if s == "" {
		return nil, nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05-07:00", "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return &t, nil
		}
	}
	return nil, fmt.Errorf("can't read the time %q (use ISO 8601, e.g. 2026-12-17T20:25:00+02:00)", s)
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad JSON: " + err.Error()})
		return false
	}
	return true
}

func reply(w http.ResponseWriter, v any, err error) {
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, v)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
