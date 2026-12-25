package newznab

import (
	"errors"
	"fmt"
	"regexp"
	"time"
)

// ErrorKind classifies whether an operation can be retried safely.
type ErrorKind string

const (
	Retryable ErrorKind = "retryable"
	Permanent ErrorKind = "permanent"
	Invalid   ErrorKind = "invalid"
)

// Error wraps a Newznab operation failure with retry semantics.
type Error struct {
	Kind ErrorKind
	Op   string
	Err  error
	// RetryAfter is how long the indexer asked to be left alone, if it said.
	RetryAfter time.Duration
}

// ErrRateLimited marks a refusal because the account's quota is spent.
var ErrRateLimited = errors.New("rate limited")

// ErrPaused marks a search that was not sent because the indexer is backing off.
var ErrPaused = errors.New("indexer paused")

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Op == "" {
		return redact(fmt.Sprintf("%s: %v", e.Kind, e.Err))
	}
	return redact(fmt.Sprintf("%s %s: %v", e.Kind, e.Op, e.Err))
}

var urlQuery = regexp.MustCompile(`(https?://[^\s"?&]*)[?&][^\s"]*`)

// redact drops the query from any URL in a message. Indexers put the account's
// API key there under various names, and errors end up in logs and the UI.
func redact(msg string) string { return urlQuery.ReplaceAllString(msg, "$1?…") }

func (e *Error) Unwrap() error { return e.Err }

func wrap(kind ErrorKind, op string, err error) error {
	if err == nil {
		return nil
	}
	var ne *Error
	if errors.As(err, &ne) {
		return err
	}
	return &Error{Kind: kind, Op: op, Err: err}
}

func WrapRetryable(op string, err error) error { return wrap(Retryable, op, err) }
func WrapPermanent(op string, err error) error { return wrap(Permanent, op, err) }
func WrapInvalid(op string, err error) error   { return wrap(Invalid, op, err) }

func IsRetryable(err error) bool {
	var ne *Error
	return errors.As(err, &ne) && ne.Kind == Retryable
}

func IsPermanent(err error) bool {
	var ne *Error
	return errors.As(err, &ne) && ne.Kind == Permanent
}

func IsInvalid(err error) bool {
	var ne *Error
	return errors.As(err, &ne) && ne.Kind == Invalid
}
