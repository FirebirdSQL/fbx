// Package operationerror preserves retry decisions and context errors across driver layers.
package operationerror

import (
	"context"
	"errors"
	"fmt"
)

type errTimeout struct {
	err error
}

func (e *errTimeout) Error() string {
	return fmt.Sprintf("timeout: %s", e.err.Error())
}

func (e *errTimeout) SafeToRetry() bool { return safeToRetry(e.err) }
func (e *errTimeout) Unwrap() error     { return e.err }

// MarkTimeout marks a timeout detected by the driver.
func MarkTimeout(err error) error {
	return &errTimeout{err: err}
}

// IsTimeout reports whether the driver marked a timeout in err.
func IsTimeout(err error) bool {
	var timeoutErr *errTimeout
	return errors.As(err, &timeoutErr)
}

// WithContext preserves an existing failure and its retry policy. Only the
// request's own deadline adds a timeout marker.
func WithContext(err, ctxErr error) error {
	if err == nil || ctxErr == nil {
		return err
	}
	if !errors.Is(err, ctxErr) {
		err = Join(err, ctxErr)
	}
	if ctxErr == context.DeadlineExceeded && !IsTimeout(err) {
		return MarkTimeout(err)
	}
	return err
}

type policyError struct {
	err   error
	retry bool
}

func (e *policyError) Error() string     { return e.err.Error() }
func (e *policyError) Unwrap() error     { return e.err }
func (e *policyError) SafeToRetry() bool { return e.retry }

// WithRetry attaches the retry decision for the complete operation.
func WithRetry(err error, retry bool) error {
	// Keep ordinary server errors intact when they already deny retry. Only
	// errors that could authorize retry need a wrapper to override that policy.
	if err == nil || (!retry && !safeToRetry(err)) {
		return err
	}
	return &policyError{err: err, retry: retry}
}

// Join retains cleanup diagnostics without replacing the operation's policy.
// A cleanup failure following a successful operation cannot authorize retry.
func Join(operation, cleanup error) error {
	if cleanup == nil {
		return operation
	}
	return WithRetry(errors.Join(operation, cleanup), safeToRetry(operation))
}

func safeToRetry(err error) bool {
	var classified interface{ SafeToRetry() bool }
	return errors.As(err, &classified) && classified.SafeToRetry()
}
