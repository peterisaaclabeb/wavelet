package main

import (
	"bytes"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"wavelet/internal/core"

	wastore "go.mau.fi/whatsmeow/store"
)

// The page itself needs no token, and a login key opens only what linking needs.
func TestLoginPageAccess(t *testing.T) {
	c := connectorOn(t, newSQLiteStore(t))
	h := protect(routes(c), nil, "s3cret")
	try := func(method, path, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:8780"+path, strings.NewReader("{}"))
		r.Header.Set("Content-Type", "application/json")
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for path, want := range map[string]string{"/login": "<title>Link an account", "/login.js": "'use strict'"} {
		w := try("GET", path, "")
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("GET %s: %d", path, w.Code)
		}
		if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Errorf("GET %s: policy %q lets other sites frame it", path, csp)
		}
	}
	key := core.NewLoginKey("s3cret", time.Now())
	old := core.NewLoginKey("s3cret", time.Now().Add(-core.LoginKeyLife-time.Second))
	other := core.NewLoginKey("another", time.Now())
	for _, tc := range []struct {
		method, path, auth string
		want               int
	}{
		{"GET", "/api/status", "", 401},
		{"GET", "/api/status", key, 200},
		{"GET", "/api/settings", key, 200},
		{"GET", "/api/status", old, 401},
		{"GET", "/api/status", other, 401},
		{"GET", "/api/status", "9999999999.", 401},
		{"POST", "/api/accounts/447700900111/cancel", key, 404}, // let in; no such account
		{"GET", "/api/chats", key, 401},
		{"GET", "/api/messages", key, 401},
		{"POST", "/api/send", key, 401},
		{"POST", "/mcp", key, 401},
		{"PATCH", "/api/settings", key, 401},
		{"DELETE", "/api/accounts/447700900111", key, 401},
		{"POST", "/api/accounts/447700900111/relink", key, 401},
		{"POST", "/login", "", 401},
	} {
		if w := try(tc.method, tc.path, tc.auth); w.Code != tc.want {
			t.Errorf("%s %s with %q: %d, want %d", tc.method, tc.path, tc.auth, w.Code, tc.want)
		}
	}
}

func TestLoginQRAndCancel(t *testing.T) {
	c := connectorOn(t, newSQLiteStore(t))
	f := newAPIFixture(t, c)
	a := c.addWhatsApp(&wastore.Device{}, newAccountKey)
	if code, _ := f.call(t, "GET", "/api/accounts/new/qr", ""); code != 404 {
		t.Errorf("no QR code yet: status %d, want 404", code)
	}
	a.lastQR = "2@abc,def,ghi"
	code, raw := f.call(t, "GET", "/api/accounts/new/qr", "")
	if _, err := png.Decode(bytes.NewReader([]byte(raw))); code != 200 || err != nil {
		t.Errorf("QR code: status %d, %v", code, err)
	}
	if code, _ := f.call(t, "POST", "/api/accounts/new/cancel", `{}`); code != 200 || len(c.Accounts()) != 2 {
		t.Errorf("cancel: status %d, %d accounts left, want the 2 linked ones", code, len(c.Accounts()))
	}
	if code, _ := f.call(t, "POST", "/api/accounts/447700900111/cancel", `{}`); code != 409 || f.wa.unlinked {
		t.Errorf("cancelling a linked account: status %d, unlinked %v; it must be left alone", code, f.wa.unlinked)
	}
	for body, want := range map[string]string{
		`{"method":"fax"}`:                       "unknown method",
		`{"method":"code"}`:                      "give the phone number",
		`{"method":"qr","phone":"447700900123"}`: "needs no phone number",
	} {
		if code, raw := f.call(t, http.MethodPost, "/api/accounts", body); code != 400 || !strings.Contains(raw, want) {
			t.Errorf("POST /api/accounts %s: %d %s", body, code, raw)
		}
	}
}
