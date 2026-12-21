package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"wavelet/internal/core"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/mdp/qrterminal/v3"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// tgNewKey names a Telegram account being logged in by QR code (its number is known once it logs in).
const tgNewKey = core.NewTelegramLogin

// tgLoginTimeout is how long a login may wait for the QR code to be scanned, or for the code or password.
const tgLoginTimeout = 10 * time.Minute

var (
	errTelegramOff = mark(errors.New("telegram is switched off: set TELEGRAM_API_ID and TELEGRAM_API_HASH "+
		"(from my.telegram.org, under API development tools) and restart"), errOff)

	// What a login can run into. The gotd adapter turns Telegram's errors into these, so the login steps can be
	// tested without Telegram.
	errTGPasswordNeeded = errors.New("this account has a two-step verification password")
	errTGWrongCode      = errors.New("wrong code: try again")
	errTGCodeExpired    = errors.New("the code has expired: start again")
	errTGWrongPassword  = errors.New("wrong password: try again")
	errTGNoAccount      = errors.New("this number has no Telegram account: sign up in the Telegram app first")
)

// tgAccount is one Telegram user account, logged in (or being logged in) the way Telegram Desktop is.
type tgAccount struct {
	*Connector
	ctx    context.Context // cancelled when the account is removed or the server stops
	cancel context.CancelFunc
	done   chan struct{} // closed when run has returned
	wake   chan struct{} // a login was asked for
	input  chan tgInput  // codes and passwords sent through the API

	dbmu sync.Mutex // keeps session writes and the rename after login apart

	mu           sync.Mutex
	key          string // "tg:<phone>", or tgNewKey while logging in by QR code
	log          waLog.Logger
	user         string // the logged-in user's name
	saved        bool   // the account has a session in the database that once logged in
	loggedOut    bool   // Telegram rejected the saved session (logged out on another device)
	login        *tgLogin
	loginErr     string // why the last login failed
	clientCancel context.CancelFunc
	histDone     int // chats whose history has been fetched…
	histTotal    int // …out of this many (0 = not fetching)

	api       atomic.Pointer[telegram.Client] // while connected
	linked    atomic.Bool
	connected atomic.Bool
	removed   atomic.Bool
	self      atomic.Int64 // the logged-in user's ID
	gaps      atomic.Pointer[updates.Manager]

	started      atomic.Bool   // run has started
	historyPause time.Duration // between history requests, so Telegram doesn't slow the account down
	net          tgNetwork     // Telegram itself, once connected
}

// tgNetwork is what an account asks of Telegram once connected. Tests use a fake.
type tgNetwork interface {
	rpc() tgRPC // nil while not connected
	download(ctx context.Context, loc tg.InputFileLocationClass, w io.Writer) error
}

// tgClient is the real Telegram, through the account's connected client.
type tgClient struct{ a *tgAccount }

func (n tgClient) rpc() tgRPC {
	if cl := n.a.api.Load(); cl != nil {
		return cl.API()
	}
	return nil
}

func (n tgClient) download(ctx context.Context, loc tg.InputFileLocationClass, w io.Writer) error {
	cl := n.a.api.Load()
	if cl == nil {
		return mark(errors.New("not connected to Telegram"), errNotConnected)
	}
	_, err := cl.Download(loc).Stream(ctx, w)
	return err
}

// tgLogin is a login in progress. phone "" = by QR code.
type tgLogin struct {
	phone   string
	stage   string // "" (starting), "qr", "code" or "password"
	url     string // tg://login?token=… while stage is "qr"
	via     string // where the code was sent
	hint    string // the password hint
	started bool   // a client was started for it (with a fresh session)
	cancel  context.CancelFunc
}

type tgInput struct {
	kind, value string
	reply       chan error
}

// addTelegram starts managing a Telegram account. Call run (in a goroutine) to connect it.
func (c *Connector) addTelegram(name string) *tgAccount {
	if c.base == nil {
		c.base = context.Background()
	}
	log := c.log
	if log == nil {
		log = waLog.Noop
	}
	a := &tgAccount{Connector: c, key: name, log: log.Sub(name), done: make(chan struct{}),
		wake: make(chan struct{}, 1), input: make(chan tgInput), historyPause: time.Second}
	a.net = tgClient{a}
	a.ctx, a.cancel = context.WithCancel(c.base)
	c.addAccount(a)
	return a
}

func (a *tgAccount) Name() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.key
}

func (a *tgAccount) lg() waLog.Logger {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.log
}

func (a *tgAccount) Network() string { return netTelegram }
func (a *tgAccount) Linked() bool    { return a.linked.Load() }
func (a *tgAccount) Connected() bool { return a.linked.Load() && a.connected.Load() }
func (a *tgAccount) stop()           { a.cancel() }

func (a *tgAccount) Status() AccountStatus {
	s := AccountStatus{Account: a.Name(), Network: netTelegram, Linked: a.Linked(), Connected: a.Connected()}
	a.mu.Lock()
	defer a.mu.Unlock()
	s.PushName, s.Error = a.user, a.loginErr
	if a.histTotal > 0 && a.histDone < a.histTotal {
		s.History = fmt.Sprintf("fetching: %d of %d chats", a.histDone, a.histTotal)
	}
	if a.loggedOut && s.Error == "" {
		s.Error = "logged out of Telegram (removed under Devices?): link it again"
	}
	if l := a.login; l != nil {
		s.Linking = true
		switch l.stage {
		case "qr":
			s.WaitingQR, s.LoginURL = true, l.url
		case "code":
			s.WaitingCode, s.CodeSentVia = true, l.via
		case "password":
			s.WaitingPassword, s.PasswordHint = true, l.hint
		}
	}
	return s
}

// LinkTelegram starts logging in a Telegram account: by QR code without a phone number, else with a login code.
func (c *Connector) LinkTelegram(phone string) (Account, error) {
	if c.tgAPIID == 0 {
		return nil, errTelegramOff
	}
	phone = strings.TrimPrefix(accountName(phone), "tg:")
	if phone != "" && !phoneRe.MatchString(phone) {
		return nil, fmt.Errorf("%q isn't a phone number: use the country code and number (e.g. +447700900123)", phone)
	}
	key := tgNewKey
	if phone != "" {
		key = "tg:" + phone
	}
	var a *tgAccount
	for _, x := range c.Accounts() {
		if x.Name() == key {
			if x.Linked() {
				return nil, mark(fmt.Errorf("%s is already linked", key), errConflict)
			}
			a, _ = x.(*tgAccount)
		}
	}
	if a == nil {
		a = c.addTelegram(key)
		c.background(a.run)
	}
	a.startLogin(phone)
	return a, nil
}

// startLogin replaces any login in progress with a new one and (re)starts the client for it.
func (a *tgAccount) startLogin(phone string) {
	a.mu.Lock()
	if a.login != nil && a.login.cancel != nil {
		a.login.cancel()
	}
	a.login = &tgLogin{phone: phone}
	a.loginErr = ""
	if a.clientCancel != nil {
		a.clientCancel()
	}
	a.mu.Unlock()
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// Relink logs the account out of Telegram and logs it in again (with a code sent to its number).
func (a *tgAccount) Relink(ctx context.Context) error {
	if a.tgAPIID == 0 {
		return errTelegramOff
	}
	if a.Linked() {
		cl := a.api.Load()
		if cl == nil {
			return mark(errors.New("not connected to Telegram right now; try again in a moment"), errNotConnected)
		}
		if _, err := cl.API().AuthLogOut(ctx); err != nil {
			return fmt.Errorf("logging out of Telegram: %w", err)
		}
		a.linked.Store(false)
	}
	phone := strings.TrimPrefix(a.Name(), "tg:")
	if !phoneRe.MatchString(phone) {
		phone = "" // no number known: QR code
	}
	a.startLogin(phone)
	return nil
}

// unlink logs out of Telegram (Wavelet leaves Settings › Devices) and forgets the session. Messages are kept.
func (a *tgAccount) unlink(ctx context.Context) (string, error) {
	a.removed.Store(true)
	warning := ""
	if a.Linked() {
		if cl := a.api.Load(); cl == nil {
			warning = "not connected, so Telegram couldn't be told: also remove Wavelet in Telegram under Settings › Devices"
		} else if _, err := cl.API().AuthLogOut(ctx); err != nil {
			warning = "Telegram couldn't be told (" + err.Error() + "): also remove Wavelet in Telegram under Settings › Devices"
		}
	}
	a.cancel()
	a.waitStopped()
	if err := a.store.DeleteTGAccount(ctx, a.Name()); err != nil {
		a.removed.Store(false)
		return "", err
	}
	a.linked.Store(false)
	a.lg().Infof("Unlinked")
	return warning, nil
}

// waitStopped waits (a little) for run to return, so it writes no session after it is deleted.
func (a *tgAccount) waitStopped() {
	if !a.started.Load() {
		return // never ran (or will see it was cancelled as it starts)
	}
	select {
	case <-a.done:
	case <-time.After(5 * time.Second):
	}
}

// ---------- connection ----------

// wantClient says whether there is anything to connect for: a session that is logged in, or a login.
func (a *tgAccount) wantClient() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.login != nil || (a.saved && !a.loggedOut)
}

// run keeps the account connected while it is logged in or logging in, until the account is removed.
func (a *tgAccount) run() {
	a.started.Store(true)
	defer close(a.done)
	wait := time.Duration(0)
	for a.ctx.Err() == nil {
		if !a.wantClient() {
			select {
			case <-a.wake:
			case <-a.ctx.Done():
			}
			continue
		}
		ctx, cancel := context.WithCancel(a.ctx)
		a.mu.Lock()
		a.clientCancel = cancel
		a.mu.Unlock()
		start := time.Now()
		err := a.runClient(ctx)
		restarted := ctx.Err() != nil
		cancel()
		a.connected.Store(false)
		a.api.Store(nil)
		a.forgetUnfinished()
		if a.ctx.Err() != nil || restarted {
			continue
		}
		if err == nil {
			wait = 0
			continue
		}
		if time.Since(start) > 5*time.Minute {
			wait = 0
		}
		wait = min(max(2*wait, 5*time.Second), 2*time.Minute)
		a.lg().Warnf("Telegram: %v; reconnecting in %s", err, wait)
		select {
		case <-time.After(wait):
		case <-a.wake:
		case <-a.ctx.Done():
		}
	}
}

// forgetUnfinished deletes the session of an account that never finished logging in, once its client stopped.
func (a *tgAccount) forgetUnfinished() {
	a.mu.Lock()
	drop := !a.saved && a.login == nil && !a.removed.Load()
	name := a.key
	a.mu.Unlock()
	if drop {
		_ = a.store.DeleteTGAccount(context.Background(), name)
	}
}

func (a *tgAccount) runClient(ctx context.Context) error {
	// A new login starts from a fresh session: an old one may have been logged out.
	a.mu.Lock()
	l, name := a.login, a.key
	fresh := l != nil && !l.started
	if l != nil {
		l.started = true
	}
	a.mu.Unlock()
	if fresh {
		a.dbmu.Lock()
		err := a.store.DeleteTGAccount(ctx, name)
		a.dbmu.Unlock()
		if err != nil {
			return err
		}
	}
	disp := tg.NewUpdateDispatcher()
	scanned := qrlogin.OnLoginToken(disp)
	// The updates manager keeps where syncing left off, and catches up on what was missed after a restart.
	store := tgStateStorage{a}
	gaps := updates.New(updates.Config{Handler: a.tgUpdateHandler(), Storage: store, AccessHasher: store,
		UserAccessHasher: store, MaxChannelDifferenceConcurrency: 4})
	a.gaps.Store(gaps)
	cl := telegram.NewClient(a.tgAPIID, a.tgAPIHash, telegram.Options{
		SessionStorage: tgSessionStorage{a},
		UpdateHandler: telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
			_ = disp.Handle(ctx, u) // the QR login's token updates
			return gaps.Handle(ctx, u)
		}),
		Device: telegram.DeviceConfig{DeviceModel: a.deviceName, SystemVersion: runtime.GOOS,
			AppVersion: version, SystemLangCode: "en", LangCode: "en"},
		OnConnectionState: func(s telegram.ConnectionState) {
			a.connected.Store(s == telegram.ConnectionStateReady)
		},
	})
	return cl.Run(ctx, func(ctx context.Context) error {
		a.api.Store(cl)
		st, err := cl.Auth().Status(ctx)
		if err != nil {
			return err
		}
		if !st.Authorized {
			a.linked.Store(false)
			a.mu.Lock()
			l := a.login
			if l == nil && a.saved && !a.loggedOut {
				a.loggedOut = true
				a.log.Warnf("Telegram no longer accepts this login (it was logged out on another device): link it again")
			}
			a.mu.Unlock()
			if l == nil {
				return nil
			}
			lctx, cancel := context.WithTimeout(ctx, tgLoginTimeout)
			a.mu.Lock()
			l.cancel = cancel
			a.mu.Unlock()
			user, err := a.doLogin(lctx, gotdAuth{cl: cl, scanned: scanned}, l)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err() // stopped, or replaced by another login
				}
				a.loginFailed(l, err)
				return nil
			}
			st.User = user
		}
		if err := a.loggedIn(ctx, st.User); err != nil {
			return err
		}
		a.connected.Store(true)
		go a.fetchHistory(ctx, cl.API())
		return gaps.Run(ctx, cl.API(), a.self.Load(), updates.AuthOptions{OnStart: func(context.Context) {
			a.lg().Infof("Receiving Telegram messages")
		}})
	})
}

// tgSessionStorage keeps gotd's session (the auth key) in the database under the account's current name.
type tgSessionStorage struct{ a *tgAccount }

func (s tgSessionStorage) LoadSession(ctx context.Context) ([]byte, error) {
	s.a.dbmu.Lock()
	defer s.a.dbmu.Unlock()
	data, err := s.a.store.TGSession(ctx, s.a.Name())
	if err == nil && data == nil {
		return nil, session.ErrNotFound
	}
	return data, err
}

func (s tgSessionStorage) StoreSession(ctx context.Context, data []byte) error {
	s.a.dbmu.Lock()
	defer s.a.dbmu.Unlock()
	if s.a.removed.Load() {
		return nil
	}
	return s.a.store.SetTGSession(ctx, s.a.Name(), data)
}

// loggedIn names the account after its phone number and marks it linked.
func (a *tgAccount) loggedIn(ctx context.Context, u *tg.User) error {
	name := "tg:" + u.Phone
	if u.Phone == "" {
		name = "tg:" + strconv.FormatInt(u.ID, 10)
	}
	if old := a.Name(); old != name {
		// The same Telegram account logged in again (e.g. by QR after being logged out): this one replaces it.
		for _, x := range a.Accounts() {
			if t, ok := x.(*tgAccount); ok && t != a && t.Name() == name {
				t.removed.Store(true)
				t.cancel()
				t.waitStopped()
				a.removeAccount(t)
			}
		}
		a.dbmu.Lock()
		err := a.store.RenameTGAccount(ctx, old, name)
		if err == nil {
			a.mu.Lock()
			a.key = name
			a.log = a.Connector.logger().Sub(name)
			a.mu.Unlock()
		}
		a.dbmu.Unlock()
		if err != nil {
			return fmt.Errorf("saving the login: %w", err)
		}
	}
	a.mu.Lock()
	a.user = strings.TrimSpace(u.FirstName + " " + u.LastName)
	a.saved, a.loggedOut, a.login, a.loginErr = true, false, nil, ""
	log := a.log
	a.mu.Unlock()
	a.self.Store(u.ID)
	a.linked.Store(true)
	log.Infof("Logged in to Telegram")
	return nil
}

func (c *Connector) logger() waLog.Logger {
	if c.log == nil {
		return waLog.Noop
	}
	return c.log
}

func (a *tgAccount) loginFailed(l *tgLogin, err error) {
	if errors.Is(err, context.DeadlineExceeded) {
		err = errors.New("nobody finished logging in within 10 minutes: start again")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.login != l {
		return
	}
	a.login, a.loginErr = nil, err.Error()
	a.log.Warnf("Telegram login failed: %v", err)
}

// ---------- logging in ----------

// tgAuth is what logging in needs from Telegram; gotdAuth is the real one, tests use a fake.
type tgAuth interface {
	sendCode(ctx context.Context, phone string) (hash, via string, err error)
	signIn(ctx context.Context, phone, code, hash string) (*tg.User, error)
	password(ctx context.Context, password string) (*tg.User, error)
	passwordHint(ctx context.Context) string
	// qr shows login links (renewed about every 30 seconds) until one is scanned.
	qr(ctx context.Context, show func(url string)) (*tg.User, error)
}

// doLogin runs one login to the end: QR code or code, then the password when the account has one.
func (a *tgAccount) doLogin(ctx context.Context, au tgAuth, l *tgLogin) (*tg.User, error) {
	var user *tg.User
	var err error
	if l.phone == "" {
		a.setStage(l, "qr", nil)
		user, err = au.qr(ctx, func(url string) {
			a.setStage(l, "qr", func() { l.url = url })
			log := a.lg()
			log.Infof("Not logged in yet. In Telegram on your phone open Settings > Devices > Link Desktop Device and scan:")
			qrterminal.GenerateHalfBlock(url, qrterminal.L, os.Stdout)
		})
	} else {
		var hash, via string
		hash, via, err = au.sendCode(ctx, "+"+l.phone)
		if err != nil {
			return nil, err
		}
		a.setStage(l, "code", func() { l.via = via })
		a.lg().Infof("Telegram sent a login code by %s", via)
		user, err = a.waitCode(ctx, au, l, "+"+l.phone, hash)
	}
	if errors.Is(err, errTGPasswordNeeded) {
		a.mu.Lock()
		asked := l.stage == "password"
		a.mu.Unlock()
		if !asked { // QR code: Telegram asks for the password after the scan
			a.askPassword(ctx, au, l)
		}
		user, err = a.waitPassword(ctx, au, l)
	}
	return user, err
}

func (a *tgAccount) askPassword(ctx context.Context, au tgAuth, l *tgLogin) {
	hint := au.passwordHint(ctx)
	a.setStage(l, "password", func() { l.hint = hint })
}

func (a *tgAccount) setStage(l *tgLogin, stage string, f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	l.stage, l.url = stage, ""
	if f != nil {
		f()
	}
}

// waitCode takes codes until one is right. The stage moves on before the API hears back, so whoever sent the code
// never sees the login still waiting for one.
func (a *tgAccount) waitCode(ctx context.Context, au tgAuth, l *tgLogin, phone, hash string) (*tg.User, error) {
	for {
		in, err := a.next(ctx, "code")
		if err != nil {
			return nil, err
		}
		user, err := au.signIn(ctx, phone, in.value, hash)
		switch {
		case err == nil:
			a.setStage(l, "", nil)
			in.reply <- nil
			return user, nil
		case errors.Is(err, errTGPasswordNeeded):
			a.askPassword(ctx, au, l)
			in.reply <- nil
			return nil, err
		case errors.Is(err, errTGWrongCode):
			in.reply <- err
		default:
			in.reply <- err
			return nil, err
		}
	}
}

func (a *tgAccount) waitPassword(ctx context.Context, au tgAuth, l *tgLogin) (*tg.User, error) {
	for {
		in, err := a.next(ctx, "password")
		if err != nil {
			return nil, err
		}
		user, err := au.password(ctx, in.value)
		if err == nil {
			a.setStage(l, "", nil)
		}
		in.reply <- err
		if !errors.Is(err, errTGWrongPassword) {
			return user, err
		}
	}
}

// next waits for a code or password sent through the API.
func (a *tgAccount) next(ctx context.Context, kind string) (tgInput, error) {
	for {
		select {
		case in := <-a.input:
			if in.kind == kind {
				return in, nil
			}
			in.reply <- fmt.Errorf("waiting for the %s, not a %s", kind, in.kind)
		case <-ctx.Done():
			return tgInput{}, ctx.Err()
		}
	}
}

// Submit hands the login a code ("code") or the two-step password ("password") and returns its outcome.
// The password is only passed on to Telegram: it is never stored or logged.
func (a *tgAccount) Submit(ctx context.Context, kind, value string) error {
	value = strings.TrimSpace(value)
	if kind == "code" {
		value = strings.NewReplacer(" ", "", "-", "").Replace(value)
	}
	if value == "" {
		return fmt.Errorf("no %s given", kind)
	}
	a.mu.Lock()
	stage, logging := "", a.login != nil
	if logging {
		stage = a.login.stage
	}
	a.mu.Unlock()
	if stage != kind {
		what := map[string]string{"": "logging in", "qr": "waiting for the QR code to be scanned",
			"code": "waiting for the login code", "password": "waiting for the two-step password"}[stage]
		if a.Linked() {
			what = "already logged in"
		} else if !logging {
			what = "not logging in (start with POST /api/accounts)"
		}
		return fmt.Errorf("%s isn't waiting for a %s: it is %s", a.Name(), kind, what)
	}
	r := make(chan error, 1)
	select {
	case a.input <- tgInput{kind: kind, value: value, reply: r}:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
		return errors.New("the login isn't ready for it yet; try again")
	}
	select {
	case err := <-r:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// gotdAuth logs in through a running gotd client.
type gotdAuth struct {
	cl      *telegram.Client
	scanned qrlogin.LoggedIn
}

func (g gotdAuth) sendCode(ctx context.Context, phone string) (string, string, error) {
	res, err := g.cl.Auth().SendCode(ctx, phone, auth.SendCodeOptions{})
	if err != nil {
		if tgerr.Is(err, "PHONE_NUMBER_INVALID") {
			return "", "", errors.New("telegram says this phone number is invalid")
		}
		return "", "", err
	}
	sent, ok := res.(*tg.AuthSentCode)
	if !ok {
		return "", "", fmt.Errorf("unexpected answer from Telegram (%T)", res)
	}
	via := "Telegram"
	switch sent.Type.(type) {
	case *tg.AuthSentCodeTypeApp:
		via = "a message in the Telegram app"
	case *tg.AuthSentCodeTypeSMS, *tg.AuthSentCodeTypeSMSWord, *tg.AuthSentCodeTypeSMSPhrase, *tg.AuthSentCodeTypeFirebaseSMS:
		via = "SMS"
	case *tg.AuthSentCodeTypeCall:
		via = "a phone call"
	case *tg.AuthSentCodeTypeFragmentSMS:
		via = "Fragment"
	case *tg.AuthSentCodeTypeEmailCode:
		via = "email"
	}
	return sent.PhoneCodeHash, via, nil
}

func (g gotdAuth) signIn(ctx context.Context, phone, code, hash string) (*tg.User, error) {
	a, err := g.cl.Auth().SignIn(ctx, phone, code, hash)
	var signUp *auth.SignUpRequired
	switch {
	case errors.Is(err, auth.ErrPasswordAuthNeeded):
		return nil, errTGPasswordNeeded
	case tgerr.Is(err, "PHONE_CODE_INVALID", "PHONE_CODE_EMPTY"):
		return nil, errTGWrongCode
	case tgerr.Is(err, "PHONE_CODE_EXPIRED"):
		return nil, errTGCodeExpired
	case errors.As(err, &signUp):
		return nil, errTGNoAccount
	}
	return userOf(a, err)
}

func (g gotdAuth) password(ctx context.Context, password string) (*tg.User, error) {
	a, err := g.cl.Auth().Password(ctx, password)
	if errors.Is(err, auth.ErrPasswordInvalid) {
		return nil, errTGWrongPassword
	}
	return userOf(a, err)
}

func (g gotdAuth) passwordHint(ctx context.Context) string {
	p, err := g.cl.API().AccountGetPassword(ctx)
	if err != nil {
		return ""
	}
	return p.Hint
}

func (g gotdAuth) qr(ctx context.Context, show func(url string)) (*tg.User, error) {
	a, err := g.cl.QR().Auth(ctx, g.scanned, func(_ context.Context, t qrlogin.Token) error {
		show(t.URL())
		return nil
	})
	if tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
		return nil, errTGPasswordNeeded
	}
	return userOf(a, err)
}

func userOf(a *tg.AuthAuthorization, err error) (*tg.User, error) {
	if err != nil {
		return nil, err
	}
	u, ok := a.User.(*tg.User)
	if !ok {
		return nil, fmt.Errorf("unexpected user from Telegram (%T)", a.User)
	}
	return u, nil
}
