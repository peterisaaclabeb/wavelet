package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCLIStatusErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer right" {
			writeJSON(w, 401, map[string]string{"error": "missing or wrong API token"})
			return
		}
		writeJSON(w, 200, Status{Version: "test", Accounts: []AccountStatus{{Account: "447700900111", Linked: true}}})
	}))
	defer srv.Close()

	if _, err := (client{base: srv.URL, token: "wrong"}).getStatus(); err == nil || err.Error() != "missing or wrong API token" || !answered(err) {
		t.Errorf("wrong token: err %v, want the server's message as an answer", err)
	}
	if s, err := (client{base: srv.URL, token: "right"}).getStatus(); err != nil || s.Version != "test" || len(s.Accounts) != 1 {
		t.Errorf("status: %+v, %v", s, err)
	}
	srv.Close()
	if _, err := (client{base: srv.URL}).getStatus(); err == nil || answered(err) {
		t.Errorf("server down: err %v, want a connection error (worth retrying)", err)
	}
}

func TestParseRecipient(t *testing.T) {
	for in, want := range map[string]string{
		"447700900123":                 "447700900123@s.whatsapp.net",
		"+44 7700 900-123":             "447700900123@s.whatsapp.net",
		"+20 (100) 123.4567":           "201001234567@s.whatsapp.net",
		"120363000000000000@g.us":      "120363000000000000@g.us",
		" 447700900123@s.whatsapp.net": "447700900123@s.whatsapp.net",
	} {
		if j, err := parseRecipient(in); err != nil || j.String() != want {
			t.Errorf("parseRecipient(%q) = %v, %v; want %s", in, j, err, want)
		}
	}
	for _, bad := range []string{"", "  ", "call me", "44 7700 x"} {
		if j, err := parseRecipient(bad); err == nil {
			t.Errorf("parseRecipient(%q) = %v, want an error", bad, j)
		}
	}
}
