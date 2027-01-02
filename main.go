// wavelet: our own WhatsApp connector. It links to WhatsApp as a linked device (like WhatsApp Web),
// keeps every message (with captions and album links) in PostgreSQL or SQLite, downloads media on request, and offers
// an HTTP API (/api/...) and an MCP server (/mcp) for Claude.
package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"wavelet/internal/cli"
	"wavelet/internal/config"
	"wavelet/internal/media"
	"wavelet/internal/store"
	"wavelet/internal/transcribe"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// version is set at build time (-ldflags "-X main.version=1.2.0").
var version = "dev"

// setOf makes a lookup set of a list setting.
func setOf(list []string) map[string]bool {
	m := map[string]bool{}
	for _, s := range list {
		m[s] = true
	}
	return m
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
	home, _ := os.UserHomeDir()
	cfg, args, warnings, err := config.Load(os.Args[1:], os.LookupEnv, home)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if cli.Run(cfg, args, version) {
		return
	}
	var stdio mcp.Transport // set for `wavelet mcp`: an MCP client started us and talks over stdin/stdout
	if len(args) > 0 && args[0] == "mcp" {
		stdio = &mcp.IOTransport{Reader: os.Stdin, Writer: os.Stdout}
		os.Stdout = os.Stderr // only MCP messages may reach the real stdout: logs and QR codes go to stderr
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := waLog.Stdout("wavelet", cfg.LogLevel, false)
	for _, w := range warnings {
		log.Warnf("%s", w)
	}
	if err := serve(ctx, cfg, log, stdio); err != nil {
		log.Errorf("%v", err)
		stop()
		os.Exit(1)
	}
}

// serve runs Wavelet until ctx ends (or the HTTP server fails), then stops everything in order: the HTTP server,
// the accounts, the background work, and last the database. With stdio set it also serves MCP there, and stops when
// that client leaves.
func serve(ctx context.Context, cfg config.Config, log waLog.Logger, stdio mcp.Transport) error {
	ctx, cancel := context.WithCancel(ctx) // ends the accounts and background work, also when the HTTP server fails
	defer cancel()

	// First, so that a second copy stops here: two copies on one database would both connect as the same devices.
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("http (is Wavelet already running?): %w", err)
	}
	defer ln.Close()

	sqlDB, dialect, err := store.OpenDatabase(cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer sqlDB.Close() // after everything below has stopped
	st := store.New(sqlDB, dialect)
	dbName := map[string]string{"postgres": "PostgreSQL", "sqlite3": "SQLite"}[dialect]
	container := sqlstore.NewWithDB(sqlDB, dialect, waLog.Stdout("store", "WARN", false))
	if err := container.Upgrade(ctx); err != nil {
		return fmt.Errorf("whatsmeow store: %w", err)
	}
	// Downloads, and a SQLite database, need storage that reads back what was written (see media.Check).
	if err := media.Check(cfg.MediaDir); err != nil {
		log.Errorf("Media folder: %v. Downloads may fail: put MEDIA_DIR on other storage", err)
	}
	if dialect == "sqlite3" {
		if err := media.Check(store.SQLiteDir(cfg.DatabaseURL)); err != nil {
			log.Errorf("Database folder: %v. The SQLite database may be damaged: use other storage or PostgreSQL", err)
		}
	}
	log.Infof("Database: %s", dbName)
	devices, err := container.GetAllDevices(ctx)
	if err != nil {
		return fmt.Errorf("whatsmeow devices: %w", err)
	}
	legacy := "" // older versions had one account: their chats belong to it
	if len(devices) == 1 {
		legacy = devices[0].ID.User
	}
	if err := st.Init(ctx, legacy); err != nil {
		return fmt.Errorf("database schema: %w", err)
	}
	if legacy != "" {
		if err := st.AdoptOrphans(ctx, legacy); err != nil {
			log.Warnf("giving older chats to %s: %v", legacy, err)
		}
	}
	// The name WhatsApp shows under Linked devices (set when the device links).
	wastore.DeviceProps.Os = proto.String(cfg.DeviceName)
	wastore.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()

	conn := &Connector{
		base: ctx, container: container, clientLog: waLog.Stdout("client", "WARN", false), store: st, log: log,
		dbName: dbName, deviceName: cfg.DeviceName, tokenRequired: cfg.APIToken != "",
		media:    media.New(cfg.MediaDir, cfg.HostMediaDir),
		readOnly: cfg.ReadOnly, readOnlyUnset: cfg.ReadOnlyUnset, autoDownload: setOf(cfg.AutoDownload), defaultPhone: accountName(cfg.PairPhone),
		tgAPIID: cfg.Telegram.APIID, tgAPIHash: cfg.Telegram.APIHash, tgChannels: cfg.Telegram.Channels, tgHistory: cfg.Telegram.History,
		transcriber:    transcribe.New(cfg.Transcribe),
		transcribeAuto: cfg.Transcribe.Auto,
	}
	if err := conn.loadSettings(ctx); err != nil {
		return fmt.Errorf("settings changed over the API: %w", err)
	}
	if conn.isReadOnly() {
		log.Infof("Read-only: sending is off")
	} else {
		log.Infof("Sending is on, to any chat (READ_ONLY=true turns it off)")
	}
	conn.startWorkers(ctx)
	tgNames, err := st.TGAccounts(ctx)
	if err != nil {
		return fmt.Errorf("telegram accounts: %w", err)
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
			conn.background(a.run)
			tgLinked++
		}
	}
	for _, d := range devices {
		go conn.addWhatsApp(d, "").connect()
	}
	if len(devices) == 0 {
		// Nothing linked yet: show a QR code in the logs. Pairing codes start with `wavelet login`.
		go conn.addWhatsApp(container.NewDevice(), newAccountKey).linkLoop(false)
	}
	log.Infof("Linked accounts: %d WhatsApp, %d Telegram", len(devices), tgLinked)
	if conn.tgAPIID != 0 {
		log.Infof("Telegram is on (link an account: wavelet login --telegram)")
	}
	if conn.transcriber != nil {
		when := "new voice notes as they arrive, and others on request"
		if !conn.transcribeAuto {
			when = "voice notes on request"
		}
		log.Infof("Transcribing %s (%s)", when, conn.transcriber.URL())
	}

	srv := &http.Server{Handler: protect(routes(conn), cfg.AllowedHosts, cfg.APIToken), ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() {
		log.Infof("Listening on %s (HTTP API /api, MCP /mcp)", ln.Addr())
		served <- srv.Serve(ln)
	}()
	var clientLeft chan error // stays nil, so never ready, without stdio
	if stdio != nil {
		clientLeft = make(chan error, 1)
		go func() { clientLeft <- mcpServer(conn).Run(ctx, stdio) }()
	}

	var failed error
	select {
	case <-ctx.Done():
	case err := <-served:
		failed = fmt.Errorf("http: %w", err)
	case err := <-clientLeft:
		if err != nil && ctx.Err() == nil {
			failed = fmt.Errorf("mcp: %w", err)
		}
	}
	log.Infof("Shutting down")
	shut, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	_ = srv.Shutdown(shut)
	cancel()
	conn.stop()
	log.Infof("Stopped")
	return failed
}
