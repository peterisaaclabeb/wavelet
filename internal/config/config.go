// Package config reads Wavelet's settings: from the environment (Docker), and for installs without Docker from a
// file of KEY=value lines such as wavelet.env. It is the only place that reads them.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Config is every setting, with defaults applied. The README's Settings table describes each one.
type Config struct {
	DatabaseURL  string
	LogLevel     string // DEBUG, INFO or WARN
	Listen       string // address the server listens on
	HostPort     string // the port Docker publishes it on, when that differs (WAVELET_PORT; "" = Listen's)
	DeviceName   string // the name shown under Linked devices / Devices
	APIToken     string // required as a Bearer token when set
	AllowedHosts []string
	MediaDir     string // where media is saved
	HostMediaDir string // the same folder as the host sees it ("" = MediaDir)
	ReadOnly     bool   // sending is off
	// READ_ONLY isn't set. ReadOnly is then true if SEND_ALLOW, the list of chats it replaced, is still there (even
	// empty, which meant no sending): an upgrade must not let an install send to more chats than before.
	ReadOnlyUnset bool
	AutoDownload  []string // chats whose media is downloaded as it arrives
	PairPhone     string   // the number POST /api/accounts links when the request gives none
	Telegram      Telegram
	Transcribe    Transcribe
}

// Telegram is off while APIID is 0.
type Telegram struct {
	APIID    int
	APIHash  string
	Channels bool // also keep broadcast channels' posts
	History  int  // messages fetched per chat after logging in
}

// Transcribe is off while URL is empty.
type Transcribe struct {
	URL, Model, APIKey, Language string
	Auto                         bool // transcribe new voice notes as they arrive
}

// Load reads the settings. lookup reads the environment (os.LookupEnv); home is the user's home folder ("" if
// unknown). The settings file is the one named by --config, else WAVELET_CONFIG, else ~/.wavelet/wavelet.env when
// it exists; variables set in the environment win over it. Load returns the arguments without --config, and
// warnings for settings it couldn't use (their defaults apply).
func Load(args []string, lookup func(string) (string, bool), home string) (cfg Config, rest []string, warnings []string, err error) {
	path, explicit := lookup("WAVELET_CONFIG")
	explicit = explicit && path != ""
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
	if path == "" && home != "" {
		path = filepath.Join(home, ".wavelet", "wavelet.env")
	}
	file := map[string]string{}
	if path != "" {
		b, rerr := os.ReadFile(path)
		switch {
		case rerr == nil:
			file = parseEnvFile(string(b))
		case explicit:
			return Config{}, nil, nil, fmt.Errorf("reading settings: %w", rerr)
		} // no file: settings come from the environment (Docker)
	}
	get := func(k string) string {
		if v, ok := lookup(k); ok {
			return strings.TrimSpace(v)
		}
		return file[k]
	}
	or := func(k, def string) string {
		if v := get(k); v != "" {
			return v
		}
		return def
	}

	cfg = Config{
		DatabaseURL:  get("DATABASE_URL"),
		LogLevel:     or("LOG_LEVEL", "INFO"),
		Listen:       or("LISTEN", ":8780"),
		HostPort:     get("WAVELET_PORT"),
		DeviceName:   or("DEVICE_NAME", "Wavelet"),
		APIToken:     get("API_TOKEN"),
		AllowedHosts: List(get("ALLOWED_HOSTS")),
		MediaDir:     or("MEDIA_DIR", "/data/media"),
		HostMediaDir: get("HOST_MEDIA_DIR"),
		AutoDownload: List(get("AUTO_DOWNLOAD_CHATS")),
		PairPhone:    get("PAIR_PHONE"),
		Transcribe: Transcribe{URL: get("TRANSCRIBE_URL"), Model: get("TRANSCRIBE_MODEL"),
			APIKey: get("TRANSCRIBE_API_KEY"), Language: get("TRANSCRIBE_LANGUAGE"), Auto: true},
		Telegram: Telegram{History: 200},
	}
	warn := func(format string, a ...any) { warnings = append(warnings, fmt.Sprintf(format, a...)) }

	_, oldList := file["SEND_ALLOW"]
	if _, ok := lookup("SEND_ALLOW"); ok {
		oldList = true
	}
	switch v := get("READ_ONLY"); {
	case v == "":
		cfg.ReadOnlyUnset, cfg.ReadOnly = true, oldList
		if oldList {
			warn("SEND_ALLOW is no longer used: sending is off until you choose. Replace it with READ_ONLY=false (send to any chat) or READ_ONLY=true (never send)")
		}
	default:
		b, perr := strconv.ParseBool(v)
		if perr != nil {
			warn("READ_ONLY must be true or false: using true, so sending is off")
			b = true
		}
		cfg.ReadOnly = b
		if oldList {
			warn("SEND_ALLOW is no longer used: remove it (READ_ONLY turns sending on or off, for every chat)")
		}
	}
	if id, hash, terr := telegramKeys(get("TELEGRAM_API_ID"), get("TELEGRAM_API_HASH")); terr != nil {
		warn("Telegram stays off: %v", terr)
	} else {
		cfg.Telegram.APIID, cfg.Telegram.APIHash = id, hash
	}
	if v := get("TELEGRAM_CHANNELS"); v != "" {
		if b, perr := strconv.ParseBool(v); perr == nil {
			cfg.Telegram.Channels = b
		} else {
			warn("TELEGRAM_CHANNELS must be true or false: using false")
		}
	}
	if v := get("TELEGRAM_HISTORY"); v != "" {
		if n, perr := strconv.Atoi(v); perr == nil && n >= 0 {
			cfg.Telegram.History = n
		} else {
			warn("TELEGRAM_HISTORY must be a number of messages: using 200")
		}
	}
	if v := get("TRANSCRIBE_AUTO"); v != "" {
		if b, perr := strconv.ParseBool(v); perr == nil {
			cfg.Transcribe.Auto = b
		} else {
			warn("TRANSCRIBE_AUTO must be true or false: using true")
		}
	}
	return cfg, rest, warnings, nil
}

// parseEnvFile reads KEY=value lines; "export ", comments and quotes around values are allowed.
func parseEnvFile(text string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "\ufeff"))
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		k, v = strings.TrimSpace(strings.TrimPrefix(k, "export ")), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		m[k] = v
	}
	return m
}

// List splits a comma-separated setting, dropping empty items.
func List(s string) []string {
	var out []string
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

var tgHashRe = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

// telegramKeys checks the API ID and hash from my.telegram.org; both empty means Telegram is off.
func telegramKeys(id, hash string) (int, string, error) {
	if id == "" && hash == "" {
		return 0, "", nil
	}
	n, err := strconv.Atoi(id)
	if err != nil || n <= 0 {
		return 0, "", errors.New("TELEGRAM_API_ID must be the number my.telegram.org shows as api_id")
	}
	if !tgHashRe.MatchString(hash) {
		return 0, "", errors.New("TELEGRAM_API_HASH must be the 32 letters and digits my.telegram.org shows as api_hash")
	}
	return n, hash, nil
}
