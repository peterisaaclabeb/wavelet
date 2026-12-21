package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"wavelet/internal/core"
)

func TestCLIStatusErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer right" {
			w.WriteHeader(401)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "missing or wrong API token"})
			return
		}
		_ = json.NewEncoder(w).Encode(core.Status{Version: "test", Accounts: []core.AccountStatus{{Account: "447700900111", Linked: true}}})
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
