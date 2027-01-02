package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"wavelet/internal/core"
)

// The HTTP API: /api/… routes, its guard against web pages, and JSON in and out. /mcp is in mcp.go.

// protect guards the API against web pages in the user's browser (cross-site requests and DNS rebinding):
// browsers' cross-origin requests are refused, the Host must be local (or in ALLOWED_HOSTS), POSTs must be JSON,
// and token (API_TOKEN), when set, is required as "Authorization: Bearer <token>".
func protect(h http.Handler, allowedHosts []string, token string) http.Handler {
	hosts := setOf(append([]string{"localhost", "127.0.0.1", "::1"}, allowedHosts...))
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
		if isLoginPage(r) {
			h.ServeHTTP(w, r)
			return
		}
		if token != "" && !loginKeyOK(r, token) && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			writeJSON(w, 401, map[string]string{"error": "missing or wrong API token"})
			return
		}
		if (r.Method == http.MethodPost || r.Method == http.MethodPatch) && strings.HasPrefix(r.URL.Path, "/api/") &&
			!strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			writeJSON(w, 415, map[string]string{"error": "send JSON with Content-Type: application/json"})
			return
		}
		h.ServeHTTP(w, r)
	}))
}

// loginKeyOK tells whether r comes from a login page opened by `wavelet login`, and asks only for what that page may do.
func loginKeyOK(r *http.Request, token string) bool {
	key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && core.LoginKeyAllows(r.Method, r.URL.Path) && core.ValidLoginKey(token, key, time.Now())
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
	// {"method": "qr"} always means a QR code, even when PAIR_PHONE is set; {"method": "code"} needs a phone.
	link := func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Phone   string `json:"phone"`
			Network string `json:"network"`
			Method  string `json:"method"`
		}
		if !readJSON(w, r, &b) {
			return
		}
		var a Account
		var err error
		switch {
		case b.Method != "" && b.Method != "qr" && b.Method != "code":
			err = fmt.Errorf("unknown method %q (qr or code)", b.Method)
		case b.Method == "qr" && b.Phone != "":
			err = errors.New("a QR code needs no phone number: leave out one of them")
		case b.Method == "code" && accountName(b.Phone) == "":
			err = errors.New("give the phone number to get a code for, with its country code")
		case b.Network == netTelegram || (b.Network == "" && networkOf(accountName(b.Phone)) == netTelegram):
			a, err = c.LinkTelegram(b.Phone)
		case b.Method == "qr" && (b.Network == "" || b.Network == netWhatsApp):
			a, err = c.LinkQR()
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
			writeJSON(w, statusOf(err, 500), map[string]string{"error": err.Error()})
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
				writeError(w, err)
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
		listMessages(w, r, c, r.URL.Query())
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
			writeFailure(w, err)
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
			writeFailure(w, err)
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
			writeFailure(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "id": m.ID, "account": m.Account})
	})
	chatRoutes(mux, c)
	loginRoutes(mux, c)
	mux.Handle("/mcp", mcpHandler(c))
	return mux
}

// statusOf is the HTTP status for an error: by its kind (see core.Mark), else fallback (400 for a request that
// can't be done as asked, 500 for a failure reading the database).
func statusOf(err error, fallback int) int {
	for _, k := range []struct {
		kind error
		code int
	}{
		{errNoAccount, 404}, {errNotFound, 404}, {errReadOnly, 403}, {errAmbiguous, 409}, {errConflict, 409},
		{errOff, 501}, {errNotConnected, 503}, {errNoMedia, 400}, {errNotAudio, 400},
	} {
		if errors.Is(err, k.kind) {
			return k.code
		}
	}
	return fallback
}

// writeError answers {"error": "..."} with the error's status (see statusOf; 400 if it has no kind).
func writeError(w http.ResponseWriter, err error) {
	writeJSON(w, statusOf(err, 400), map[string]string{"error": err.Error()})
}

// writeFailure is writeError for the routes that answer {"success": false, "error": "..."} (as the bridge Wavelet
// replaces did).
func writeFailure(w http.ResponseWriter, err error) {
	writeJSON(w, statusOf(err, 400), map[string]any{"success": false, "error": err.Error()})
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
		writeJSON(w, statusOf(err, 500), map[string]string{"error": err.Error()})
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
