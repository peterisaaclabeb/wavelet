package cli

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"wavelet/internal/core"
)

// loginOptions is what `wavelet login` was asked for.
type loginOptions struct {
	network  string // "" = not said
	method   string // "qr", "code" or "" (not said)
	phone    string
	terminal bool // no page
}

func parseLogin(args []string) (loginOptions, error) {
	var o loginOptions
	setMethod := func(m string) error {
		if o.method != "" && o.method != m {
			return errors.New("choose one: --qr or --code")
		}
		o.method = m
		return nil
	}
	setNetwork := func(n string) error {
		if o.network != "" && o.network != n {
			return errors.New("choose one: --whatsapp or --telegram")
		}
		o.network = n
		return nil
	}
	for _, a := range args {
		var err error
		switch a {
		case "--telegram", "-t":
			err = setNetwork(core.Telegram)
		case "--whatsapp":
			err = setNetwork(core.WhatsApp)
		case "--qr":
			err = setMethod("qr")
		case "--code":
			err = setMethod("code")
		case "--terminal":
			o.terminal = true
		default:
			if strings.HasPrefix(a, "-") {
				err = fmt.Errorf("unknown option %s (see: wavelet help)", a)
			}
			o.phone += a // a number may be written with spaces
		}
		if err != nil {
			return o, err
		}
	}
	if o.phone == "" {
		return o, nil
	}
	if core.NetworkOf(core.AccountName(o.phone)) == core.Telegram {
		if err := setNetwork(core.Telegram); err != nil {
			return o, err
		}
	}
	if o.method == "qr" {
		return o, errors.New("a QR code needs no phone number: leave out --qr or the number")
	}
	o.method = "code"
	return o, nil
}

// start asks the server to start the login o describes, and returns the account's name for now.
func (cl client) start(o loginOptions) string {
	var r struct {
		Account string `json:"account"`
	}
	exitOn(cl.call(http.MethodPost, "/api/accounts", map[string]string{"network": o.network, "method": o.method, "phone": o.phone}, &r))
	return r.Account
}

// loginInTerminal shows the codes, and asks for what is missing, in the terminal.
func (cl client) loginInTerminal(o loginOptions) {
	if o.network == "" {
		o.network = core.WhatsApp
	}
	if o.method != "qr" && o.phone == "" {
		orQR := ", or Enter for a QR code"
		if o.method == "code" {
			orQR = ""
		}
		fmt.Printf("Your %s number, with country code (e.g. 447700900123)%s: ", core.NetworkLabel(o.network), orQR)
		o.phone = readLine()
		if o.phone != "" {
			o.method = "code"
		} else if o.method == "" {
			o.method = "qr"
		}
	}
	account := cl.start(o)
	if o.network == core.Telegram {
		cl.followTGLogin(account)
		return
	}
	cl.waitLinked(account, o.method == "qr")
}

// loginInBrowser opens the login page (or shows its address) and waits until an account is linked there. port is the
// server's port on this computer, which Docker may publish on another one than it listens on.
func (cl client) loginInBrowser(o loginOptions, port string) {
	s, err := cl.getStatus()
	exitOn(err)
	before := linkedDevices(s)
	account := ""
	if o.method == "qr" || o.phone != "" {
		if o.network == "" {
			o.network = core.WhatsApp
		}
		account = cl.start(o)
	}
	page := loginURL(port, cl.token, o, account, time.Now())
	if openBrowser(page) {
		fmt.Printf("Opening the login page in your browser. If it doesn't appear, open:\n\n  %s\n\n", page)
	} else {
		fmt.Printf("Open this page in your browser to link your account:\n\n  %s\n\n", page)
	}
	fmt.Println("Waiting until you're done there. (To do it here instead: Ctrl+C, then add --terminal.)")
	name, err := cl.waitPage(account, before, core.LoginKeyLife, time.Second)
	exitOn(err)
	fmt.Printf("\nLinked %s. Done.\n", name)
}

// loginURL is the login page's address. What follows # stays in the browser: it is never sent or logged.
func loginURL(port, token string, o loginOptions, account string, now time.Time) string {
	v := url.Values{}
	for k, val := range map[string]string{"network": o.network, "method": o.method, "account": account} {
		if val != "" {
			v.Set(k, val)
		}
	}
	if token != "" {
		v.Set("key", core.NewLoginKey(token, now))
	}
	u := "http://127.0.0.1:" + port + "/login"
	if len(v) > 0 {
		u += "#" + v.Encode()
	}
	return u
}

func linkedDevices(s core.Status) map[string]bool {
	m := map[string]bool{}
	for _, a := range s.Accounts {
		if a.Linked {
			m[a.Account+" "+a.Device] = true
		}
	}
	return m
}

// waitPage waits until an account that wasn't linked before is, and returns its name. It also shows a WhatsApp
// pairing code for account, if it gets one.
func (cl client) waitPage(account string, before map[string]bool, limit, every time.Duration) (string, error) {
	shown := ""
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(every) {
		s, err := cl.getStatus()
		if err != nil {
			if answered(err) {
				return "", err
			}
			continue
		}
		for _, a := range s.Accounts {
			if a.Linked && a.Connected && !before[a.Account+" "+a.Device] {
				return a.Account, nil
			}
			if account != "" && a.Account == account && a.PairCode != "" && a.PairCode != shown {
				shown = a.PairCode
				fmt.Printf("\n  Pairing code: %s\n", shown)
			}
		}
	}
	return "", fmt.Errorf("nothing was linked in %d minutes; run it again", int(limit.Minutes()))
}

// openBrowser opens u in the default browser, and tells whether there was one to open: there isn't in Docker or over
// SSH. Tests replace it.
var openBrowser = func(u string) bool {
	if os.Getenv("SSH_CONNECTION") != "" {
		return false
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return false
		}
		cmd = exec.Command("xdg-open", u)
	}
	if cmd.Start() != nil {
		return false
	}
	go func() { _ = cmd.Wait() }()
	return true
}
