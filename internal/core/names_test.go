package core

import "testing"

func TestAccountName(t *testing.T) {
	for in, want := range map[string]string{
		"447700900456":                   "447700900456",
		" +44 7700 900-456 ":             "447700900456",
		"447700900456:12@s.whatsapp.net": "447700900456",
		"447700900456@s.whatsapp.net":    "447700900456",
		"tg:+44 7700 900456":             "tg:447700900456",
		"TG:447700900456":                "tg:447700900456",
		"":                               "",
	} {
		if got := AccountName(in); got != want {
			t.Errorf("AccountName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNetworkOf(t *testing.T) {
	for in, want := range map[string]string{"tg:5": Telegram, "tg:-1005": Telegram, "447700900456": WhatsApp,
		"120363000000000000@g.us": WhatsApp, "": WhatsApp} {
		if got := NetworkOf(in); got != want {
			t.Errorf("NetworkOf(%q) = %q, want %q", in, got, want)
		}
	}
	if NetworkLabel(Telegram) != "Telegram" || NetworkLabel(WhatsApp) != "WhatsApp" {
		t.Error("NetworkLabel")
	}
}
