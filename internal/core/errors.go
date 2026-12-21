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

// Kinds of failure. Errors are given a kind with Mark, which keeps their text; the API answers each kind with its
// own status code.
var (
	ErrNotFound     = errors.New("not found")                // a message, chat or file that doesn't exist (404)
	ErrNotConnected = errors.New("not connected")            // the network is unreachable right now (503)
	ErrOff          = errors.New("switched off in settings") // a feature that isn't set up (501)
	ErrConflict     = errors.New("conflict")                 // not in this state (409), e.g. already linked
)

// Mark gives err a kind: errors.Is(err, kind) is true, and its text is unchanged.
func Mark(err, kind error) error {
	if err == nil {
		return nil
	}
	return marked{err, kind}
}

type marked struct{ err, kind error }

func (m marked) Error() string   { return m.err.Error() }
func (m marked) Unwrap() []error { return []error{m.err, m.kind} }
