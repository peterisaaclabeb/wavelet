package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"wavelet/internal/config"
	"wavelet/internal/core"

	"github.com/mdp/qrterminal/v3"
	"golang.org/x/term"
)

// Run handles the helper commands. They talk to the running server, so use them with
// `docker compose exec wavelet wavelet <command>`. It returns false when the server should start
// (no command, serve or mcp).
func Run(cfg config.Config, args []string, version string) bool {
	if len(args) == 0 || args[0] == "serve" || args[0] == "mcp" {
		return false
	}
	port := "8780"
	if _, p, err := net.SplitHostPort(cfg.Listen); err == nil && p != "" {
		port = p
	}
	cl := client{base: "http://127.0.0.1:" + port, token: cfg.APIToken}
	switch args[0] {
	case "status":
		s, err := cl.getStatus()
		exitOn(err)
		printStatus(s)
	case "accounts":
		s, err := cl.getStatus()
		exitOn(err)
		printAccounts(s.Accounts)
	case "link":
		rest, telegram := args[1:], false
		for i, a := range rest {
			if a == "--telegram" || a == "-t" {
				rest, telegram = append(rest[:i:i], rest[i+1:]...), true
				break
			}
		}
		phone := strings.Join(rest, "")
		if telegram || core.NetworkOf(core.AccountName(phone)) == core.Telegram {
			if phone == "" {
				fmt.Print("The Telegram number to log in with, with country code (e.g. +447700900123), or Enter for a QR code: ")
				phone = readLine()
			}
			var r struct {
				Account string `json:"account"`
			}
			exitOn(cl.call(http.MethodPost, "/api/accounts", map[string]string{"network": core.Telegram, "phone": phone}, &r))
			cl.followTGLogin(r.Account)
			return true
		}
		if len(rest) == 0 {
			fmt.Print("The WhatsApp number to link, with country code (digits only, e.g. 447700900123), or Enter for a QR code: ")
			phone = readLine()
		}
		var r struct {
			Account string `json:"account"`
		}
		exitOn(cl.call(http.MethodPost, "/api/accounts", map[string]string{"phone": phone}, &r))
		cl.waitLinked(r.Account, phone == "")
	case "relink":
		account := ""
		if len(args) > 1 {
			account = strings.Join(args[1:], "")
		}
		fmt.Println("This logs the device out (it disappears from Linked devices / Devices on the phone) and links the same number again.")
		var r struct {
			Account string `json:"account"`
		}
		exitOn(cl.call(http.MethodPost, "/api/relink", map[string]string{"account": account}, &r))
		if core.NetworkOf(r.Account) == core.Telegram {
			cl.followTGLogin(r.Account)
			return true
		}
		cl.waitLinked(r.Account, false)
	case "unlink":
		if len(args) < 2 {
			exitOn(fmt.Errorf("say which account: wavelet unlink <number> (see wavelet accounts)"))
		}
		account := strings.Join(args[1:], "")
		var r struct {
			Warning string `json:"warning"`
		}
		exitOn(cl.call(http.MethodDelete, "/api/accounts/"+url.PathEscape(core.AccountName(account)), nil, &r))
		fmt.Printf("Unlinked %s. Its chats and messages are kept.\n", core.AccountName(account))
		if r.Warning != "" {
			fmt.Println("Note:", r.Warning)
		}
	case "settings":
		var st core.Settings
		exitOn(cl.call(http.MethodGet, "/api/settings", nil, &st))
		b, _ := json.MarshalIndent(st, "", "  ")
		fmt.Println(string(b))
	case "version", "--version":
		fmt.Println("wavelet", version)
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	return true
}

func usage() {
	fmt.Print(`wavelet — self-hosted WhatsApp and Telegram connector

  wavelet                   start the server (what the container runs)
  wavelet mcp               start the server for an MCP client that talks over stdin/stdout (stops with it)
  wavelet status            show the server and every account
  wavelet accounts          list the accounts (WhatsApp numbers, tg:… for Telegram) and their state
  wavelet link [number]     link a WhatsApp number (add an account): shows a pairing code to type on that phone
                                 (no number = shows a QR code in the server logs)
  wavelet link --telegram [number]
                            log in to Telegram: shows a QR code to scan in Telegram › Settings › Devices,
                                 or with a number, asks for the code Telegram sends (and the two-step password)
  wavelet relink [account]  log an account's device out and link it again (e.g. after changing DEVICE_NAME)
  wavelet unlink <account>  log an account out and stop using it (its messages are kept)
  wavelet settings          show the settings in effect
  wavelet version

The commands talk to the running server's API (see README: "Managing accounts").
In Docker: docker compose exec wavelet wavelet link
`)
}

// serverError is an error the server answered with (as opposed to not answering).
type serverError struct {
	code int
	msg  string
}

func (e *serverError) Error() string { return e.msg }

// answered reports whether err is the server's answer (a wrong API token, say), which retrying won't change,
// rather than the server not answering, which it may stop doing.
func answered(err error) bool {
	var se *serverError
	return errors.As(err, &se)
}

// call sends a JSON request to the server and reads the JSON answer into out. Errors carry the server's message.
func (cl client) call(method, path string, body, out any) error {
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, cl.base+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := cl.do(req)
	if err != nil {
		return fmt.Errorf("the server isn't answering on %s (is it running?): %w", cl.base, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) != nil || e.Error == "" {
			e.Error = "server answered " + resp.Status
		}
		return &serverError{code: resp.StatusCode, msg: e.Error}
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// waitLinked shows pairing codes for account until it is linked and connected.
// A QR link starts as account "new"; it is done when an account that wasn't linked before is.
func (cl client) waitLinked(account string, qr bool) {
	before := map[string]bool{}
	if s, err := cl.getStatus(); err == nil {
		for _, a := range s.Accounts {
			if a.Linked && a.Account != account {
				before[a.Account] = true
			}
		}
	}
	if qr {
		fmt.Println("Waiting for you to scan the QR code (see: docker compose logs -f wavelet)…")
	} else {
		fmt.Println("On that phone: WhatsApp › Settings › Linked devices › Link a device › Link with phone number instead.")
	}
	shown := ""
	for deadline := time.Now().Add(15 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		s, err := cl.getStatus()
		if err != nil {
			if answered(err) {
				exitOn(err)
			}
			continue
		}
		for _, a := range s.Accounts {
			if a.Linked && a.Connected && (a.Account == account || (qr && !before[a.Account])) {
				fmt.Printf("\nLinked %s. Done.\n", a.Account)
				return
			}
			if a.Account != account {
				continue
			}
			if a.PairRetry != "" && a.PairRetry != shown {
				shown = a.PairRetry
				fmt.Printf("\n  WhatsApp is limiting pairing codes (too many requests). Next code after %s; keep this running.\n", hhmm(a.PairRetry))
			}
			if a.PairCode != "" && a.PairCode != shown {
				shown = a.PairCode
				fmt.Printf("\n  Pairing code: %s   (a new one comes every ~2.5 minutes until linked)\n", shown)
			}
		}
	}
	exitOn(fmt.Errorf("not linked after 15 minutes; run it again"))
}

func (cl client) getStatus() (core.Status, error) {
	var s core.Status
	err := cl.call(http.MethodGet, "/api/status", nil, &s)
	return s, err
}

func printStatus(s core.Status) {
	fmt.Printf("wavelet %s, database %s\n", s.Version, s.Database)
	sending := "sending is on"
	if s.ReadOnly {
		sending = "read-only (sending is off)"
	}
	fmt.Printf("%s; auto-download in %d chat(s)\n\n", sending, s.AutoChats)
	printAccounts(s.Accounts)
}

func printAccounts(list []core.AccountStatus) {
	if len(list) == 0 {
		fmt.Println("No accounts. Link one: wavelet link")
		return
	}
	fmt.Printf("%-16s %-13s %s\n", "ACCOUNT", "STATE", "DETAILS")
	for _, a := range list {
		state, details := "not linked", ""
		switch {
		case a.Linked && a.Connected:
			state = "connected"
		case a.Linked:
			state = "disconnected"
		case a.Linking:
			state = "linking"
		}
		switch {
		case a.Linked && a.Network == core.Telegram:
			details = a.PushName
		case a.Linked:
			details = a.Device
			if a.PushName != "" {
				details += " (" + a.PushName + ")"
			}
		case a.PairCode != "":
			details = "pairing code " + a.PairCode
		case a.PairRetry != "":
			details = "WhatsApp is limiting pairing codes until " + hhmm(a.PairRetry)
		case a.PairPaused:
			details = "pairing paused: run `wavelet link " + a.Account + "`"
		case a.WaitingCode:
			details = "waiting for the login code: wavelet link --telegram " + strings.TrimPrefix(a.Account, "tg:")
		case a.WaitingPassword:
			details = "waiting for the two-step password"
		case a.WaitingQR && a.Network == core.Telegram:
			details = "waiting for the QR code to be scanned"
		case a.WaitingQR:
			details = "QR code in the server logs"
		case a.Error != "":
			details = a.Error
		}
		if a.History != "" {
			details += ", history " + a.History
		}
		fmt.Printf("%-16s %-13s %s\n", a.Account, state, details)
	}
}

// client talks to the running server's HTTP API.
type client struct {
	base  string // http://127.0.0.1:<port>
	token string // API_TOKEN ("" = none)
}

// do sends a request to the server, with the API token when there is one.
func (cl client) do(req *http.Request) (*http.Response, error) {
	if cl.token != "" {
		req.Header.Set("Authorization", "Bearer "+cl.token)
	}
	return http.DefaultClient.Do(req)
}

func exitOn(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func hhmm(rfc string) string {
	if t, err := time.Parse(time.RFC3339, rfc); err == nil {
		return t.Local().Format("15:04")
	}
	return rfc
}

var stdin = bufio.NewReader(os.Stdin)

func readLine() string {
	line, _ := stdin.ReadString('\n')
	return strings.TrimSpace(line)
}

// readSecret reads a line without showing it when the input is a terminal.
func readSecret() string {
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		b, _ := term.ReadPassword(fd)
		fmt.Println()
		return strings.TrimSpace(string(b))
	}
	return readLine()
}

// followTGLogin follows a Telegram login: it shows the QR code, or asks for the code and then the password, until the
// account is logged in. A QR login starts as tg:new and is renamed to tg:<number> once it is in.
func (cl client) followTGLogin(account string) {
	before := map[string]bool{}
	if s, err := cl.getStatus(); err == nil {
		for _, a := range s.Accounts {
			if a.Linked {
				before[a.Account] = true
			}
		}
	}
	shownURL, tries, missing := "", 0, 0
	for deadline := time.Now().Add(11 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		s, err := cl.getStatus()
		if err != nil {
			if answered(err) {
				exitOn(err)
			}
			continue
		}
		var me *core.AccountStatus
		for i, a := range s.Accounts {
			if a.Network == core.Telegram && a.Linked && a.Connected && (a.Account == account || (account == core.NewTelegramLogin && !before[a.Account])) {
				name := a.Account
				if a.PushName != "" {
					name += " (" + a.PushName + ")"
				}
				fmt.Printf("\nLogged in to Telegram as %s. Done.\n", name)
				return
			}
			if a.Account == account {
				me = &s.Accounts[i]
			}
		}
		switch {
		case me == nil && account == core.NewTelegramLogin:
			if missing++; missing >= 3 { // renamed after logging in, to a name that was linked before
				fmt.Println("\nLogged in to Telegram. Done (see: wavelet accounts).")
				return
			}
		case me == nil:
			continue
		case me.WaitingQR && me.LoginURL != "" && me.LoginURL != shownURL:
			shownURL = me.LoginURL
			fmt.Println("\nIn Telegram on your phone open Settings › Devices › Link Desktop Device and scan this (a new one comes every 30 seconds):")
			qrterminal.GenerateHalfBlock(shownURL, qrterminal.L, os.Stdout)
		case me.WaitingCode:
			fmt.Printf("The login code Telegram sent you (by %s): ", cmp.Or(me.CodeSentVia, "Telegram"))
			cl.tgSubmit(account, "code", readLine(), &tries)
		case me.WaitingPassword:
			hint := ""
			if me.PasswordHint != "" {
				hint = " (hint: " + me.PasswordHint + ")"
			}
			fmt.Printf("This account has a two-step verification password%s. Password: ", hint)
			cl.tgSubmit(account, "password", readSecret(), &tries)
		case !me.Linking && me.Error != "":
			exitOn(fmt.Errorf("%s", me.Error))
		}
	}
	exitOn(fmt.Errorf("not logged in after 10 minutes; run it again"))
}

func (cl client) tgSubmit(account, kind, value string, tries *int) {
	err := cl.call(http.MethodPost, "/api/accounts/"+url.PathEscape(account)+"/"+kind, map[string]string{kind: value}, nil)
	if err == nil {
		fmt.Println("Checking…")
		return
	}
	if *tries++; *tries >= 5 {
		exitOn(err)
	}
	fmt.Println(err)
}
