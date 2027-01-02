package core

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strconv"
	"strings"
	"time"
)

// LoginKeyLife is how long a login page opened by `wavelet login` works when API_TOKEN is set.
const LoginKeyLife = 15 * time.Minute

// NewLoginKey makes a key that lets the login page link accounts until it expires, so the page (and the browser's
// history) never holds API_TOKEN itself. It is "<expiry>.<signature>", signed with the token.
func NewLoginKey(token string, now time.Time) string {
	expiry := strconv.FormatInt(now.Add(LoginKeyLife).Unix(), 10)
	return expiry + "." + signLoginKey(token, expiry)
}

// ValidLoginKey tells whether key was made with token and hasn't expired.
func ValidLoginKey(token, key string, now time.Time) bool {
	expiry, sig, ok := strings.Cut(key, ".")
	if !ok || token == "" || !hmac.Equal([]byte(sig), []byte(signLoginKey(token, expiry))) {
		return false
	}
	t, err := strconv.ParseInt(expiry, 10, 64)
	return err == nil && now.Unix() < t
}

func signLoginKey(token, expiry string) string {
	h := hmac.New(sha256.New, []byte(token))
	h.Write([]byte("wavelet login page " + expiry))
	return hex.EncodeToString(h.Sum(nil))
}

// LoginKeyAllows tells whether a login key is enough for a request: only what linking an account takes, never
// reading messages, sending, or unlinking.
func LoginKeyAllows(method, urlPath string) bool {
	for _, r := range []string{"GET /api/status", "GET /api/settings", "GET /api/accounts/*/qr", "POST /api/accounts",
		"POST /api/accounts/*/code", "POST /api/accounts/*/password", "POST /api/accounts/*/cancel"} {
		if ok, _ := path.Match(r, method+" "+urlPath); ok {
			return true
		}
	}
	return false
}
