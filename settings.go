package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// SEND_ALLOW and AUTO_DOWNLOAD_CHATS can also change while Wavelet runs (PATCH /api/settings, not over MCP: an AI
// must not widen whom it may message). A change is kept in the database and replaces wavelet.env's list, also after
// a restart, until it is reset (POST /api/settings/reset).

// The wa_state keys of the lists changed over the API.
const (
	sendAllowKey    = "setting:send_allow"
	autoDownloadKey = "setting:auto_download_chats"
)

// mayMessage tells whether chat is in SEND_ALLOW.
func (c *Connector) mayMessage(chat string) bool {
	c.listsMu.RLock()
	defer c.listsMu.RUnlock()
	return c.sendAllow[chat]
}

// autoDownloads tells whether chat is in AUTO_DOWNLOAD_CHATS.
func (c *Connector) autoDownloads(chat string) bool {
	c.listsMu.RLock()
	defer c.listsMu.RUnlock()
	return c.autoDownload[chat]
}

// loadSettings applies the lists changed over the API earlier (else wavelet.env's stay).
func (c *Connector) loadSettings(ctx context.Context) error {
	c.listsMu.Lock()
	defer c.listsMu.Unlock()
	c.keepEnvLists()
	for key, list := range map[string]*map[string]bool{sendAllowKey: &c.sendAllow, autoDownloadKey: &c.autoDownload} {
		v, err := c.store.GetState(ctx, key)
		if err != nil {
			return err
		}
		if v != "" {
			*list = set(strings.TrimPrefix(v, "list:"))
			c.logger().Infof("%s was changed over the API: using that list, not wavelet.env's (reset: POST /api/settings/reset)",
				map[string]string{sendAllowKey: "SEND_ALLOW", autoDownloadKey: "AUTO_DOWNLOAD_CHATS"}[key])
		}
	}
	return nil
}

// keepEnvLists remembers wavelet.env's lists before the first change (call it holding listsMu).
func (c *Connector) keepEnvLists() {
	if !c.envKept {
		c.envSendAllow, c.envAutoDownload, c.envKept = c.sendAllow, c.autoDownload, true
	}
}

// ChangeSettings replaces the lists given in ch, checking each chat ID first, and keeps them in the database.
func (c *Connector) ChangeSettings(ctx context.Context, ch SettingsChange) (Settings, error) {
	type change struct {
		key  string
		list *map[string]bool
		ids  []string
	}
	var changes []change
	for _, x := range []struct {
		key  string
		list *map[string]bool
		ids  *[]string
	}{{sendAllowKey, &c.sendAllow, ch.SendAllow}, {autoDownloadKey, &c.autoDownload, ch.AutoDownloadChats}} {
		if x.ids == nil {
			continue
		}
		ids := []string{}
		for _, id := range *x.ids {
			_, chat, err := normalizeChat(id)
			if err != nil {
				return Settings{}, err
			}
			ids = append(ids, chat)
		}
		changes = append(changes, change{x.key, x.list, ids})
	}
	if len(changes) == 0 {
		return Settings{}, fmt.Errorf("nothing to change: give send_allow or auto_download_chats (a list of chats)")
	}
	c.listsMu.Lock()
	c.keepEnvLists()
	for _, x := range changes {
		// "list:" keeps an empty list apart from no change at all.
		if err := c.store.SetState(ctx, x.key, "list:"+strings.Join(x.ids, ",")); err != nil {
			c.listsMu.Unlock()
			return Settings{}, err
		}
		*x.list = setOf(x.ids)
	}
	c.listsMu.Unlock()
	return c.Settings(), nil
}

// ResetSettings goes back to wavelet.env's lists.
func (c *Connector) ResetSettings(ctx context.Context) (Settings, error) {
	c.listsMu.Lock()
	for _, key := range []string{sendAllowKey, autoDownloadKey} {
		if err := c.store.SetState(ctx, key, ""); err != nil {
			c.listsMu.Unlock()
			return Settings{}, err
		}
	}
	if c.envKept {
		c.sendAllow, c.autoDownload = c.envSendAllow, c.envAutoDownload
	}
	c.listsMu.Unlock()
	return c.Settings(), nil
}

func (c *Connector) Status() Status {
	c.listsMu.RLock()
	s := Status{Accounts: []AccountStatus{}, Database: c.dbName, SendAllow: len(c.sendAllow), AutoChats: len(c.autoDownload),
		Version: version, ServerTime: time.Now().Format(time.RFC3339)}
	c.listsMu.RUnlock()
	allUp := true
	for _, a := range c.Accounts() {
		as := a.Status()
		s.Accounts = append(s.Accounts, as)
		if as.Linked {
			s.Linked = true
			allUp = allUp && as.Connected
		}
	}
	s.Connected = s.Linked && allUp
	return s
}

func (c *Connector) Settings() Settings {
	keys := func(m map[string]bool) []string {
		out := []string{}
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	c.listsMu.RLock()
	defer c.listsMu.RUnlock()
	s := Settings{Database: c.dbName, DeviceName: c.deviceName, SendAllow: keys(c.sendAllow),
		AutoDownloadChats: keys(c.autoDownload), MediaDir: c.media.Shown(), TokenRequired: c.tokenRequired, Telegram: c.tgAPIID != 0,
		Transcribe: c.transcribeMode()}
	for key, name := range map[string]string{sendAllowKey: "send_allow", autoDownloadKey: "auto_download_chats"} {
		if v, _ := c.store.GetState(context.Background(), key); v != "" {
			s.Changed = append(s.Changed, name)
		}
	}
	slices.Sort(s.Changed)
	return s
}
