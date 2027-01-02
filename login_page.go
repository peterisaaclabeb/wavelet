package main

import (
	"embed"
	"errors"
	"fmt"
	"net/http"

	"rsc.io/qr"
)

// The login page (GET /login): links an account by QR code or text code in the browser. It is static and holds
// nothing secret: everything it shows comes from the API, which asks for its key when API_TOKEN is set. Opening it
// never starts a login by itself, so a web page that links to it can't either.

//go:embed login.html login.js
var loginFiles embed.FS

// isLoginPage tells the page's own files, which are served without API_TOKEN.
func isLoginPage(r *http.Request) bool {
	return r.Method == http.MethodGet && (r.URL.Path == "/login" || r.URL.Path == "/login.js")
}

func loginRoutes(mux *http.ServeMux, c *Connector) {
	file := func(name, ctype string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			b, err := loginFiles.ReadFile(name)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			h := w.Header()
			h.Set("Content-Type", ctype)
			h.Set("Cache-Control", "no-store")
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("X-Content-Type-Options", "nosniff")
			// frame-ancestors: another site must not show this page inside its own.
			h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; "+
				"img-src blob:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
			_, _ = w.Write(b)
		}
	}
	mux.HandleFunc("GET /login", file("login.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET /login.js", file("login.js", "text/javascript; charset=utf-8"))

	// The QR code an account is waiting for, as a PNG.
	mux.HandleFunc("GET /api/accounts/{account}/qr", func(w http.ResponseWriter, r *http.Request) {
		a, err := c.Account(r.PathValue("account"))
		if err != nil {
			writeError(w, err)
			return
		}
		s := a.Status()
		text := first(s.QR, s.LoginURL)
		if text == "" {
			writeError(w, mark(fmt.Errorf("%s has no QR code to scan right now", a.Name()), errNotFound))
			return
		}
		code, err := qr.Encode(text, qr.L)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(code.PNG())
	})
	// Stop linking an account that isn't linked. One that is linked is left alone (409).
	mux.HandleFunc("POST /api/accounts/{account}/cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := c.cancelLink(r); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	})
}

func (c *Connector) cancelLink(r *http.Request) error {
	name := accountName(r.PathValue("account"))
	if name == "" {
		return errors.New("say which account")
	}
	a, err := c.Account(name)
	if err != nil {
		return err
	}
	if a.Linked() {
		return mark(fmt.Errorf("%s is linked: unlink it instead", a.Name()), errConflict)
	}
	if _, err := a.unlink(r.Context()); err != nil {
		return err
	}
	c.removeAccount(a)
	return nil
}
