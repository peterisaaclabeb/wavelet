package core

import "strings"

// Networks an account can be on.
const (
	WhatsApp = "whatsapp"
	Telegram = "telegram"
)

// NewTelegramLogin names a Telegram account while it logs in by QR code (its phone number isn't known yet).
const NewTelegramLogin = "tg:new"

// AccountName reads an account as people write it: "+44 7700 900456", "447700900456" or a JID for WhatsApp,
// "tg:+44 7700 900456" for Telegram.
func AccountName(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 3 && strings.EqualFold(s[:3], "tg:") {
		return "tg:" + AccountName(s[3:])
	}
	if i := strings.IndexByte(s, '@'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimPrefix(strings.NewReplacer(" ", "", "-", "").Replace(s), "+")
}

// NetworkOf tells which network an account or chat name belongs to.
func NetworkOf(name string) string {
	if strings.HasPrefix(name, "tg:") {
		return Telegram
	}
	return WhatsApp
}

// NetworkLabel is a network's name as people write it.
func NetworkLabel(network string) string {
	if network == Telegram {
		return "Telegram"
	}
	return "WhatsApp"
}
