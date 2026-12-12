package agent

import (
	"errors"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
)

// Error is an operation error with a machine code (codes are client.Code*)
// and a localizable message for people. Err is the low-level cause: it goes
// to the log, never to API responses.
type Error struct {
	Code string
	Msg  i18n.Message
	Err  error
	// Limit — the limit a slot_limit error refers to (nil for other codes).
	Limit *client.SlotLimit
}

// Error is English: "<code>: <message>[: <cause>]".
func (e *Error) Error() string {
	if e.Err != nil {
		return e.Code + ": " + e.Msg.String() + ": " + e.Err.Error()
	}
	return e.Code + ": " + e.Msg.String()
}

// Localize renders the message (without the code and the low-level cause) in l.
func (e *Error) Localize(l i18n.Lang) string { return e.Msg.In(l) }

func (e *Error) Unwrap() error { return e.Err }

func errf(code string, msg i18n.Message) *Error { return &Error{Code: code, Msg: msg} }

// CodeOf returns the machine code of err (internal unless it is an *Error).
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return client.CodeInternal
}

// LimitOf returns the limit a slot_limit error refers to (nil otherwise).
func LimitOf(err error) *client.SlotLimit {
	var e *Error
	if errors.As(err, &e) {
		return e.Limit
	}
	return nil
}

// MessageOf returns the message for an API response (no details of
// internal errors).
func MessageOf(err error) i18n.Message {
	var e *Error
	if errors.As(err, &e) {
		return e.Msg
	}
	return i18n.M("agent.internal")
}
