package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
)

func TestTelegramConfig(t *testing.T) {
	if id, hash, err := telegramConfig("", ""); id != 0 || hash != "" || err != nil {
		t.Fatalf("unset: %d %q %v", id, hash, err)
	}
	if id, _, err := telegramConfig(" 12345 ", "0123456789abcdef0123456789ABCDEF"); id != 12345 || err != nil {
		t.Fatalf("valid: %d %v", id, err)
	}
	for _, c := range [][2]string{{"abc", "0123456789abcdef0123456789abcdef"}, {"12345", "short"}, {"12345", ""}, {"", "0123456789abcdef0123456789abcdef"}} {
		if _, _, err := telegramConfig(c[0], c[1]); err == nil {
			t.Fatalf("accepted %q %q", c[0], c[1])
		}
	}
}

// fakeTGAuth stands in for Telegram: code is the right login code, password the two-step password ("" = none).
type fakeTGAuth struct {
	code, pw string
	scan     chan struct{} // a QR code is scanned
}

var fakeUser = &tg.User{ID: 42, Phone: "447700900123", FirstName: "Ada", LastName: "Lovelace"}

func (f *fakeTGAuth) sendCode(ctx context.Context, phone string) (string, string, error) {
	return "hash", "SMS", nil
}

func (f *fakeTGAuth) signIn(ctx context.Context, phone, code, hash string) (*tg.User, error) {
	switch {
	case phone != "+447700900123" || hash != "hash":
		return nil, errors.New("bad phone or hash")
	case code != f.code:
		return nil, errTGWrongCode
	case f.pw != "":
		return nil, errTGPasswordNeeded
	}
	return fakeUser, nil
}

func (f *fakeTGAuth) password(ctx context.Context, password string) (*tg.User, error) {
	if password != f.pw {
		return nil, errTGWrongPassword
	}
	return fakeUser, nil
}

func (f *fakeTGAuth) passwordHint(ctx context.Context) string { return "first pet" }

func (f *fakeTGAuth) qr(ctx context.Context, show func(url string)) (*tg.User, error) {
	show("tg://login?token=AAAA")
	select {
	case <-f.scan:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if f.pw != "" {
		return nil, errTGPasswordNeeded
	}
	return fakeUser, nil
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

type loginResult struct {
	user *tg.User
	err  error
}

func startFakeLogin(t *testing.T, a *tgAccount, au tgAuth, phone string) (*tgLogin, chan loginResult) {
	t.Helper()
	l := &tgLogin{phone: phone}
	a.mu.Lock()
	a.login = l
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	done := make(chan loginResult, 1)
	go func() {
		u, err := a.doLogin(ctx, au, l)
		done <- loginResult{u, err}
	}()
	return l, done
}

func TestTelegramLoginWithCodeAndPassword(t *testing.T) {
	c := newTestConnector(t)
	c.tgAPIID = 1
	a := c.addTelegram("tg:447700900123")
	ctx := context.Background()
	_, done := startFakeLogin(t, a, &fakeTGAuth{code: "12345", pw: "s3cret-pw"}, "447700900123")

	waitFor(t, "the code", func() bool { return a.Status().WaitingCode })
	if s := a.Status(); s.CodeSentVia != "SMS" || !s.Linking || s.Linked {
		t.Fatalf("waiting for the code: %+v", s)
	}
	if err := a.Submit(ctx, "password", "s3cret-pw"); err == nil || !strings.Contains(err.Error(), "waiting for the login code") {
		t.Fatalf("a password while waiting for the code: %v", err)
	}
	if err := a.Submit(ctx, "code", "11111"); !errors.Is(err, errTGWrongCode) {
		t.Fatalf("wrong code: %v", err)
	}
	if err := a.Submit(ctx, "code", "12 345"); err != nil {
		t.Fatalf("right code (with a space): %v", err)
	}
	// The stage has already moved on when the code is answered.
	if s := a.Status(); !s.WaitingPassword || s.PasswordHint != "first pet" || s.WaitingCode {
		t.Fatalf("waiting for the password: %+v", s)
	}
	if err := a.Submit(ctx, "password", "wrong"); !errors.Is(err, errTGWrongPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	if err := a.Submit(ctx, "password", "s3cret-pw"); err != nil {
		t.Fatalf("right password: %v", err)
	}
	r := <-done
	if r.err != nil || r.user != fakeUser {
		t.Fatalf("login: %+v %v", r.user, r.err)
	}
	b, _ := json.Marshal(a.Status())
	if bytes.Contains(b, []byte("s3cret")) {
		t.Fatalf("the password shows in the status: %s", b)
	}
}

func TestTelegramLoginByQR(t *testing.T) {
	c := newTestConnector(t)
	c.tgAPIID = 1
	a := c.addTelegram(tgNewKey)
	f := &fakeTGAuth{pw: "pw", scan: make(chan struct{})}
	_, done := startFakeLogin(t, a, f, "")

	waitFor(t, "the QR code", func() bool { return a.Status().LoginURL != "" })
	if s := a.Status(); !s.WaitingQR || s.LoginURL != "tg://login?token=AAAA" {
		t.Fatalf("QR: %+v", s)
	}
	if err := a.Submit(context.Background(), "code", "12345"); err == nil {
		t.Fatal("a code was taken while waiting for the QR code")
	}
	close(f.scan)
	waitFor(t, "the password", func() bool { return a.Status().WaitingPassword })
	if s := a.Status(); s.LoginURL != "" || s.WaitingQR {
		t.Fatalf("the QR code still shows: %+v", s)
	}
	if err := a.Submit(context.Background(), "password", "pw"); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.err != nil || r.user != fakeUser {
		t.Fatalf("login: %v", r.err)
	}
}

func TestTelegramLoginGivesUp(t *testing.T) {
	c := newTestConnector(t)
	a := c.addTelegram("tg:447700900123")
	l := &tgLogin{phone: "447700900123"}
	a.login = l
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := a.doLogin(ctx, &fakeTGAuth{code: "1"}, l)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a timeout: %v", err)
	}
	a.loginFailed(l, err)
	if s := a.Status(); s.Linking || !strings.Contains(s.Error, "10 minutes") {
		t.Fatalf("after giving up: %+v", s)
	}
	// A login that was replaced by a newer one leaves no error behind.
	newer := &tgLogin{phone: "447700900123"}
	a.login = newer
	a.loginErr = ""
	a.loginFailed(l, errors.New("old"))
	if s := a.Status(); s.Error != "" || !s.Linking {
		t.Fatalf("the old login's failure overwrote the new one: %+v", s)
	}
}

func TestTelegramLoggedInRenames(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	if err := c.store.SetTGSession(ctx, tgNewKey, []byte("key")); err != nil {
		t.Fatal(err)
	}
	old := c.addTelegram("tg:447700900123") // the same account, logged out earlier
	old.saved, old.loggedOut = true, true
	a := c.addTelegram(tgNewKey)
	a.login = &tgLogin{}
	if err := a.loggedIn(ctx, fakeUser); err != nil {
		t.Fatal(err)
	}
	if a.Name() != "tg:447700900123" || !a.Linked() || a.Status().PushName != "Ada Lovelace" || a.Status().Linking {
		t.Fatalf("after login: %q %+v", a.Name(), a.Status())
	}
	if data, _ := c.store.TGSession(ctx, "tg:447700900123"); string(data) != "key" {
		t.Fatalf("session not moved: %q", data)
	}
	if data, _ := c.store.TGSession(ctx, tgNewKey); data != nil {
		t.Fatal("tg:new kept its session")
	}
	n := 0
	for _, x := range c.Accounts() {
		if x.Name() == "tg:447700900123" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d accounts named tg:447700900123", n)
	}
	// Without a phone number, the account is named after its user ID.
	b := c.addTelegram(tgNewKey)
	if err := b.loggedIn(ctx, &tg.User{ID: 7}); err != nil || b.Name() != "tg:7" {
		t.Fatalf("no phone: %q %v", b.Name(), err)
	}
}

func TestTelegramAccountsAPI(t *testing.T) {
	c := newTestConnector(t)
	srv := httptest.NewServer(routes(c))
	defer srv.Close()
	post := func(path, body string) (int, map[string]any) {
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var r map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&r)
		return resp.StatusCode, r
	}
	if code, r := post("/api/accounts", `{"network":"telegram"}`); code != 400 || !strings.Contains(r["error"].(string), "TELEGRAM_API_ID") {
		t.Fatalf("Telegram off: %d %v", code, r)
	}
	if code, r := post("/api/accounts", `{"network":"signal"}`); code != 400 {
		t.Fatalf("unknown network: %d %v", code, r)
	}
	c.tgAPIID, c.tgAPIHash = 1, "0123456789abcdef0123456789abcdef"
	if code, r := post("/api/accounts", `{"network":"telegram"}`); code != 200 || r["account"] != tgNewKey {
		t.Fatalf("QR login: %d %v", code, r)
	}
	if code, r := post("/api/accounts", `{"network":"telegram","phone":"+44 7700 900123"}`); code != 200 || r["account"] != "tg:447700900123" {
		t.Fatalf("code login: %d %v", code, r)
	}
	// "tg:" in the phone is enough to mean Telegram.
	if code, r := post("/api/accounts", `{"phone":"tg:201001234567"}`); code != 200 || r["account"] != "tg:201001234567" {
		t.Fatalf("tg: phone: %d %v", code, r)
	}
	if code, r := post("/api/accounts", `{"network":"telegram","phone":"12ab"}`); code != 400 {
		t.Fatalf("bad number: %d %v", code, r)
	}
	if code, r := post("/api/accounts/tg:447700900123/code", `{"code":"12345"}`); code != 400 || !strings.Contains(r["error"].(string), "isn't waiting") {
		t.Fatalf("code before Telegram asked for one: %d %v", code, r)
	}
	if code, r := post("/api/accounts/new/code", `{"code":"12345"}`); code != 400 || !strings.Contains(r["error"].(string), "WhatsApp") {
		t.Fatalf("code for a WhatsApp account: %d %v", code, r)
	}
	if code, _ := post("/api/accounts/tg:999/password", `{"password":"x"}`); code != 404 {
		t.Fatalf("unknown account: %d", code)
	}
	a, err := c.Account("TG:+44 7700 900123")
	if err != nil || a.Network() != netTelegram || !a.Status().Linking {
		t.Fatalf("lookup: %v %+v", err, a)
	}
	// A WhatsApp account and a Telegram one with the same number stay apart.
	if code, r := post("/api/accounts", `{"phone":"447700900123"}`); code != 200 || r["account"] != "447700900123" {
		t.Fatalf("WhatsApp with the same number: %d %v", code, r)
	}
	req, _ := http.NewRequest("DELETE", srv.URL+"/api/accounts/tg:447700900123", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("unlink: %v %v", err, resp.Status)
	}
	resp.Body.Close()
	if _, err := c.Account("tg:447700900123"); err == nil {
		t.Fatal("still there after unlinking")
	}
	if _, err := c.Account("447700900123"); err != nil {
		t.Fatalf("unlinking the Telegram account removed the WhatsApp one: %v", err)
	}
	if c.Settings().Telegram != true {
		t.Fatal("settings don't say Telegram is on")
	}
}
