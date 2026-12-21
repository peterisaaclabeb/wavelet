package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// env is a fake environment.
func env(kv ...string) func(string) (string, bool) {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestDefaults(t *testing.T) {
	cfg, rest, warnings, err := Load([]string{"status"}, env(), "")
	if err != nil || len(warnings) != 0 || !reflect.DeepEqual(rest, []string{"status"}) {
		t.Fatalf("rest %v, warnings %v, err %v", rest, warnings, err)
	}
	want := Config{LogLevel: "INFO", Listen: ":8780", DeviceName: "Wavelet", MediaDir: "/data/media",
		Telegram: Telegram{History: 200}, Transcribe: Transcribe{Auto: true}}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("defaults:\n got %+v\nwant %+v", cfg, want)
	}
}

func TestFileAndEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wavelet.env")
	os.WriteFile(path, []byte("\ufeff# comment\nDATABASE_URL=sqlite:///x.db\nexport DEVICE_NAME = \"My PC\"\n"+
		"SEND_ALLOW= a@g.us, ,tg:5 \nLISTEN=:1\nnot a setting\n"), 0o600)
	cfg, rest, _, err := Load([]string{"--config", path, "status", "--config=" + path}, env("LISTEN", ":2"), "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rest, []string{"status"}) {
		t.Errorf("rest %v", rest)
	}
	if cfg.DatabaseURL != "sqlite:///x.db" || cfg.DeviceName != "My PC" || cfg.Listen != ":2" ||
		!reflect.DeepEqual(cfg.SendAllow, []string{"a@g.us", "tg:5"}) {
		t.Errorf("got %+v", cfg)
	}

	// WAVELET_CONFIG names the file; ~/.wavelet/wavelet.env is used when there is none.
	if cfg, _, _, _ := Load(nil, env("WAVELET_CONFIG", path), ""); cfg.DeviceName != "My PC" {
		t.Errorf("WAVELET_CONFIG ignored: %+v", cfg)
	}
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, ".wavelet"), 0o755)
	os.WriteFile(filepath.Join(home, ".wavelet", "wavelet.env"), []byte("DEVICE_NAME=home\n"), 0o600)
	if cfg, _, _, _ := Load(nil, env(), home); cfg.DeviceName != "home" {
		t.Errorf("~/.wavelet/wavelet.env ignored: %+v", cfg)
	}

	// A file that was asked for must exist; the default one needn't.
	if _, _, _, err := Load([]string{"--config=" + path + ".missing"}, env(), ""); err == nil {
		t.Error("a missing --config file was ignored")
	}
	if _, _, _, err := Load(nil, env(), t.TempDir()); err != nil {
		t.Errorf("no default file: %v", err)
	}
}

func TestSettingsThatCantBeUsed(t *testing.T) {
	cfg, _, warnings, err := Load(nil, env("TELEGRAM_API_ID", "abc", "TELEGRAM_API_HASH", "0123456789abcdef0123456789abcdef",
		"TELEGRAM_HISTORY", "lots", "TRANSCRIBE_AUTO", "maybe", "TELEGRAM_CHANNELS", "sometimes"), "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Telegram != (Telegram{History: 200}) || !cfg.Transcribe.Auto {
		t.Errorf("defaults not kept: %+v", cfg)
	}
	all := strings.Join(warnings, "\n")
	for _, w := range []string{"Telegram stays off", "TELEGRAM_HISTORY", "TRANSCRIBE_AUTO", "TELEGRAM_CHANNELS"} {
		if !strings.Contains(all, w) {
			t.Errorf("no warning about %s in %q", w, all)
		}
	}
}

func TestTelegramKeys(t *testing.T) {
	if id, hash, err := telegramKeys("", ""); id != 0 || hash != "" || err != nil {
		t.Fatalf("unset: %d %q %v", id, hash, err)
	}
	cfg, _, warnings, _ := Load(nil, env("TELEGRAM_API_ID", " 12345 ", "TELEGRAM_API_HASH", "0123456789abcdef0123456789ABCDEF",
		"TELEGRAM_CHANNELS", "true", "TELEGRAM_HISTORY", "0"), "")
	if cfg.Telegram != (Telegram{APIID: 12345, APIHash: "0123456789abcdef0123456789ABCDEF", Channels: true}) || len(warnings) != 0 {
		t.Fatalf("valid: %+v %v", cfg.Telegram, warnings)
	}
	for _, c := range [][2]string{{"abc", "0123456789abcdef0123456789abcdef"}, {"12345", "short"}, {"12345", ""},
		{"", "0123456789abcdef0123456789abcdef"}, {"-1", "0123456789abcdef0123456789abcdef"}} {
		if _, _, err := telegramKeys(c[0], c[1]); err == nil {
			t.Errorf("accepted %q %q", c[0], c[1])
		}
	}
}
