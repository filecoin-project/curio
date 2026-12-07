package pdp

import (
	"errors"
	"net/url"

	"github.com/filecoin-project/curio/lib/keysmith"
)

// RedactError returns err with FOC grant secrets removed from its message.
// A *url.Error is copied so the redacted URL is what Error prints, and the cause still unwraps.
// Any other error whose text contained a grant is replaced by that redacted text.
// A nil error is returned as nil. An error whose text has no grant is returned as itself.
func RedactError(err error) error {
	if err == nil {
		return nil
	}
	uerr, ok := err.(*url.Error)
	if ok && uerr != nil {
		cleaned := *uerr
		cleaned.URL = keysmith.Redact(uerr.URL)
		if uerr.Err != nil {
			cleaned.Err = redactCause(uerr.Err)
		}
		return &cleaned
	}
	msg := keysmith.Redact(err.Error())
	if msg == err.Error() {
		return err
	}
	return errors.New(msg)
}

// redactCause returns err when its message has no grant.
// When the message does, the result's text is redacted and Unwrap is err.
func redactCause(err error) error {
	msg := keysmith.Redact(err.Error())
	if msg == err.Error() {
		return err
	}
	return &redactedCause{err: err, msg: msg}
}

// redactedCause is an error whose text had a grant removed.
// Unwrap is the original cause. Timeout and Temporary are forwarded so a url.Error still reports them.
type redactedCause struct {
	err error
	msg string
}

// Error returns the redacted message.
func (e *redactedCause) Error() string { return e.msg }

// Unwrap returns the original cause.
func (e *redactedCause) Unwrap() error { return e.err }

// Timeout reports the cause's timeout flag. A cause without one is not a timeout.
func (e *redactedCause) Timeout() bool {
	t, ok := e.err.(interface{ Timeout() bool })
	return ok && t.Timeout()
}

// Temporary reports the cause's temporary flag. A cause without one is not temporary.
func (e *redactedCause) Temporary() bool {
	t, ok := e.err.(interface{ Temporary() bool })
	return ok && t.Temporary()
}
