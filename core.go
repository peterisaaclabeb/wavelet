package main

import (
	"wavelet/internal/core"
	"wavelet/internal/store"
)

// Names for internal/core's types and helpers, while the rest of package main moves into its own packages (see
// docs/design/code-review-2026-12-21.md). Each goes once nothing here uses it.
type (
	Message        = core.Message
	Chat           = core.Chat
	MessageQuery   = core.MessageQuery
	ChatQuery      = core.ChatQuery
	AccountStatus  = core.AccountStatus
	Status         = core.Status
	Settings       = core.Settings
	SettingsChange = core.SettingsChange
	HistoryResult  = core.HistoryResult
	Store          = store.Store
	TGState        = store.TGState
)

const (
	netWhatsApp = core.WhatsApp
	netTelegram = core.Telegram
)

var (
	accountName  = core.AccountName
	networkOf    = core.NetworkOf
	networkLabel = core.NetworkLabel
	tgHistoryKey = store.TGHistoryKey

	errNoAccount  = core.ErrNoAccount
	errNotAllowed = core.ErrNotAllowed
	errNoMedia    = core.ErrNoMedia
	errAmbiguous  = core.ErrAmbiguous

	errNotFound     = core.ErrNotFound
	errNotConnected = core.ErrNotConnected
	errOff          = core.ErrOff
	errConflict     = core.ErrConflict
	mark            = core.Mark
)
