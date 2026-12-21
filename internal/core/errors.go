package core

import "errors"

// Errors the API and MCP map to their own answers.
var (
	ErrNoAccount  = errors.New("no such account (see GET /api/accounts)")
	ErrNotAllowed = errors.New("sending to this chat is not allowed (SEND_ALLOW)")
	ErrNoMedia    = errors.New("this message has no downloadable media")
	// ErrAmbiguous: an ID given without enough of its chat and account matches different messages.
	ErrAmbiguous = errors.New("several messages have this ID: say which chat (and, for Telegram, which account)")
)
