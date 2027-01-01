package main

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// READ_ONLY and AUTO_DOWNLOAD_CHATS can also change while Wavelet runs (PATCH /api/settings, not over MCP: an AI
// must not turn sending on for itself). A change is kept in the database and replaces wavelet.env's value, also after
// a restart, until it is reset (POST /api/settings/reset).

// The wa_state keys of the settings changed over the API.
const (
	readOnlyKey     = "setting:read_only" // "true" or "false"
	autoDownloadKey = "setting:auto_download_chats"
	oldSendAllowKey = "setting:send_allow" // the list of chats to send to, before READ_ONLY replaced it
)

// isReadOnly tells whether sending is off.
func (c *Connector) isReadOnly() bool {
	c.settingsMu.RLock()
	defer c.settingsMu.RUnlock()
	return c.readOnly
}

// autoDownloads tells whether chat is in AUTO_DOWNLOAD_CHATS.
func (c *Connector) autoDownloads(chat string) bool {
	c.settingsMu.RLock()
	defer c.settingsMu.RUnlock()
	return c.autoDownload[chat]
}

// loadSettings applies the settings changed over the API earlier (else wavelet.env's stay).
func (c *Connector) loadSettings(ctx context.Context) error {
	c.settingsMu.Lock()
	defer c.settingsMu.Unlock()
	state := map[string]string{}
	for _, key := range []string{readOnlyKey, autoDownloadKey, oldSendAllowKey} {
		v, err := c.store.GetState(ctx, key)
		if err != nil {
			return err
		}
		state[key] = v
	}
	// An older version kept a list of chats to send to here: don't let an upgrade send to every chat unasked.
	if c.readOnlyUnset && !c.readOnly && state[oldSendAllowKey] != "" {
		c.readOnly = true
		if state[readOnlyKey] == "" {
			c.logger().Warnf("The saved list of chats to send to is no longer used: sending is off until you choose. Set READ_ONLY=false (send to any chat) or READ_ONLY=true (never send)")
		}
	}
	c.keepEnvSettings()
	const changed = "%s was changed over the API: using that, not wavelet.env's (reset: POST /api/settings/reset)"
	if v := state[readOnlyKey]; v != "" {
		c.readOnly = v != "false"
		c.logger().Infof(changed, "READ_ONLY")
	}
	if v := state[autoDownloadKey]; v != "" {
		c.autoDownload = set(strings.TrimPrefix(v, "list:"))
		c.logger().Infof(changed, "AUTO_DOWNLOAD_CHATS")
	}
	return nil
}

// keepEnvSettings remembers wavelet.env's settings before the first change (call it holding settingsMu).
func (c *Connector) keepEnvSettings() {
	if !c.envKept {
		c.envReadOnly, c.envAutoDownload, c.envKept = c.readOnly, c.autoDownload, true
	}
}

// ChangeSettings replaces the settings given in ch, checking each chat ID first, and keeps them in the database.
func (c *Connector) ChangeSettings(ctx context.Context, ch SettingsChange) (Settings, error) {
	if ch.OldSendAllow != nil {
		return Settings{}, fmt.Errorf("send_allow is gone: read_only (true or false) turns sending off or on, for every chat")
	}
	if ch.ReadOnly == nil && ch.AutoDownloadChats == nil {
		return Settings{}, fmt.Errorf("nothing to change: give read_only (true or false) or auto_download_chats (a list of chats)")
	}
	var auto []string
	if ch.AutoDownloadChats != nil {
		for _, id := range *ch.AutoDownloadChats {
			_, chat, err := normalizeChat(id)
			if err != nil {
				return Settings{}, err
			}
			auto = append(auto, chat)
		}
	}
	if err := c.saveSettings(ctx, ch, auto); err != nil {
		return Settings{}, err
	}
	return c.Settings(), nil
}

func (c *Connector) saveSettings(ctx context.Context, ch SettingsChange, auto []string) error {
	c.settingsMu.Lock()
	defer c.settingsMu.Unlock()
	c.keepEnvSettings()
	if ch.ReadOnly != nil {
		if err := c.store.SetState(ctx, readOnlyKey, strconv.FormatBool(*ch.ReadOnly)); err != nil {
			return err
		}
		c.readOnly = *ch.ReadOnly
	}
	if ch.AutoDownloadChats != nil {
		// "list:" keeps an empty list apart from no change at all.
		if err := c.store.SetState(ctx, autoDownloadKey, "list:"+strings.Join(auto, ",")); err != nil {
			return err
		}
		c.autoDownload = setOf(auto)
	}
	return nil
}

// ResetSettings goes back to wavelet.env's settings.
func (c *Connector) ResetSettings(ctx context.Context) (Settings, error) {
	c.settingsMu.Lock()
	for _, key := range []string{readOnlyKey, autoDownloadKey} {
		if err := c.store.SetState(ctx, key, ""); err != nil {
			c.settingsMu.Unlock()
			return Settings{}, err
		}
	}
	if c.envKept {
		c.readOnly, c.autoDownload = c.envReadOnly, c.envAutoDownload
	}
	c.settingsMu.Unlock()
	return c.Settings(), nil
}

func (c *Connector) Status() Status {
	c.settingsMu.RLock()
	s := Status{Accounts: []AccountStatus{}, Database: c.dbName, ReadOnly: c.readOnly, AutoChats: len(c.autoDownload),
		Version: version, ServerTime: time.Now().Format(time.RFC3339)}
	c.settingsMu.RUnlock()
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
	c.settingsMu.RLock()
	defer c.settingsMu.RUnlock()
	s := Settings{Database: c.dbName, DeviceName: c.deviceName, ReadOnly: c.readOnly,
		AutoDownloadChats: keys(c.autoDownload), MediaDir: c.media.Shown(), TokenRequired: c.tokenRequired, Telegram: c.tgAPIID != 0,
		Transcribe: c.transcribeMode()}
	for key, name := range map[string]string{readOnlyKey: "read_only", autoDownloadKey: "auto_download_chats"} {
		if v, _ := c.store.GetState(context.Background(), key); v != "" {
			s.Changed = append(s.Changed, name)
		}
	}
	slices.Sort(s.Changed)
	return s
}
