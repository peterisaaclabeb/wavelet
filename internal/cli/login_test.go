package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"wavelet/internal/core"
)

func TestParseLogin(t *testing.T) {
	for args, want := range map[string]loginOptions{
		"":                                 {},
		"--qr":                             {method: "qr"},
		"--telegram --qr":                  {network: core.Telegram, method: "qr"},
		"--code":                           {method: "code"},
		"+44 7700 900123":                  {method: "code", phone: "+447700900123"},
		"-t --code 447700900123":           {network: core.Telegram, method: "code", phone: "447700900123"},
		"tg:447700900123 --terminal":       {network: core.Telegram, method: "code", phone: "tg:447700900123", terminal: true},
		"--whatsapp --code --terminal 447": {network: core.WhatsApp, method: "code", phone: "447", terminal: true},
	} {
		if got, err := parseLogin(strings.Fields(args)); err != nil || got != want {
			t.Errorf("%q: %+v, %v; want %+v", args, got, err, want)
		}
	}
	for _, args := range []string{"--qr --code", "--qr 447700900123", "--telegram --whatsapp", "--whatsapp tg:447700900123", "--fax"} {
		if got, err := parseLogin(strings.Fields(args)); err == nil {
			t.Errorf("%q: accepted as %+v", args, got)
		}
	}
}

func TestLoginURL(t *testing.T) {
	if u := loginURL("8780", "", loginOptions{}, "", time.Now()); u != "http://127.0.0.1:8780/login" {
		t.Error(u)
	}
	u, err := url.Parse(loginURL("9000", "s3cret", loginOptions{network: core.Telegram, method: "qr"}, "tg:new", time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	v, _ := url.ParseQuery(u.Fragment)
	if u.Host != "127.0.0.1:9000" || u.RawQuery != "" || v.Get("account") != "tg:new" || v.Get("network") != core.Telegram {
		t.Errorf("address %s", u)
	}
	if strings.Contains(u.String(), "s3cret") || !core.ValidLoginKey("s3cret", v.Get("key"), time.Now()) {
		t.Errorf("address %s: want a login key, and never the token", u)
	}
}

// The page's login is over when an account that wasn't linked before is, under whatever name.
func TestWaitPage(t *testing.T) {
	old := core.AccountStatus{Account: "447700900111", Linked: true, Connected: true, Device: "1"}
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		polls++
		s := core.Status{Accounts: []core.AccountStatus{old, {Account: "new", WaitingQR: true}}}
		if polls > 2 {
			s.Accounts[1] = core.AccountStatus{Account: "447700900222", Linked: true, Connected: polls > 3, Device: "2"}
		}
		_ = json.NewEncoder(w).Encode(s)
	}))
	defer srv.Close()
	before := linkedDevices(core.Status{Accounts: []core.AccountStatus{old}})
	name, err := client{base: srv.URL}.waitPage("new", before, time.Minute, time.Millisecond)
	if err != nil || name != "447700900222" || polls != 4 {
		t.Errorf("%q, %v after %d polls; want the new account once it is connected", name, err, polls)
	}
}
