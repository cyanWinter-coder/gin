// Copyright 2026 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"syscall"
)

// terminalKind is the unique terminal outcome of a single request.
//
// A request starts in terminalOpen. Exactly one path settles it: the chain
// completing normally, a short-circuit (Abort), a recovered panic, a
// client-side cancellation/connection loss, or a failed response write.
// The first settlement wins; every later trigger only observes the existing
// terminal state instead of starting another cleanup path.
type terminalKind int32

const (
	// terminalOpen means the request is still being processed.
	terminalOpen terminalKind = iota
	// terminalCompleted means the handler chain returned without a panic or
	// an abort and the response was produced by the normal path (including
	// ordinary 2xx/3xx/4xx responses written by handlers).
	terminalCompleted
	// terminalAborted means the chain was short-circuited with Abort.
	terminalAborted
	// terminalRecovered means a panic reached a Recovery middleware and was
	// handled as a server-side fault.
	terminalRecovered
	// terminalClientGone means the client cancelled the request or the
	// connection was broken/reset. It is a diagnostic outcome, not a server
	// panic.
	terminalClientGone
	// terminalWriteFailed means writing the response to the client failed
	// (typically a broken connection mid-body).
	terminalWriteFailed
)

// terminalState holds the unique terminal state and the one-shot finalization
// guard for one request. It is reset together with the Context whenever a
// pooled context is checked out.
type terminalState struct {
	// kind is accessed atomically so the first terminal transition is the
	// only one that takes effect, even if several teardown paths race to
	// report.
	kind atomic.Int32

	// finalized guards the canonical request finalization pass so that
	// short-circuit, panic and normal return perform the cleanup at most once.
	finalized atomic.Bool

	// cause records the first error/panic value that settled the state.
	cause error
}

// begin resets the coordinator for a freshly checked-out context.
func (t *terminalState) begin() {
	t.kind.Store(int32(terminalOpen))
	t.finalized.Store(false)
	t.cause = nil
}

// settle records the unique terminal outcome. The first settlement wins and
// reports true; subsequent settlements are ignored and report false.
func (t *terminalState) settle(kind terminalKind, cause error) bool {
	if !t.kind.CompareAndSwap(int32(terminalOpen), int32(kind)) {
		return false
	}
	t.cause = cause
	return true
}

// Kind returns the current terminal kind.
func (t *terminalState) Kind() terminalKind {
	return terminalKind(t.kind.Load())
}

// Cause returns the error that settled the terminal state, if any.
func (t *terminalState) Cause() error {
	return t.cause
}

// Settled reports whether a terminal outcome has been chosen.
func (t *terminalState) Settled() bool {
	return t.Kind() != terminalOpen
}

// finalize runs the one-shot request teardown. It is invoked exactly once
// from the request boundary (Engine.ServeHTTP) after the handler chain
// returns; the atomic guard makes repeated calls (for example from re-entrant
// handling or defensive cleanup) a no-op.
//
// Finalization only performs the idempotent header commit and records the
// terminal classification. It never chooses a new status code or appends a
// body: that decision belongs to the handler/short-circuit path or the
// Recovery error handler while the response is still uncommitted.
func (c *Context) finalize() {
	if !c.term.finalized.CompareAndSwap(false, true) {
		return
	}

	if !c.term.Settled() {
		switch {
		case c.writermem.WriteError() != nil:
			// A write failure latched on the canonical writer is the
			// terminal network outcome.
			c.term.settle(terminalWriteFailed, c.writermem.WriteError())
		case c.IsAborted():
			c.term.settle(terminalAborted, nil)
		default:
			c.term.settle(terminalCompleted, nil)
		}
	}

	// Ensure the status line/headers are handed to the connection exactly
	// once. WriteHeaderNow is itself guarded by the writer's written state,
	// so this is safe after the chain's own flush.
	c.writermem.WriteHeaderNow()
}

// classifyRecoveredPanic decides whether a value recovered from a panic
// represents the client going away (request cancellation, deadline, closed
// or reset connection, or net/http's abort sentinel) rather than a genuine
// server panic.
//
// Such failures are recorded as diagnostics only: the connection can no
// longer receive a status/body, and they must never be reported through the
// "[Recovery] panic recovered" server-fault path or turned into a synthetic
// 500. The returned error is the panic value normalized to an error for
// c.Errors and log formatting.
func classifyRecoveredPanic(rec any) (clientGone bool, err error) {
	if e, ok := rec.(error); ok {
		err = e
	} else if rec != nil {
		err = fmt.Errorf("%v", rec)
	}

	if err == nil {
		return false, nil
	}

	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, http.ErrAbortHandler) {
		return true, err
	}

	return false, err
}

// responseCommitted reports whether the canonical response writer has already
// committed its status line/headers (or the connection was hijacked). Once
// committed the status and headers can no longer be changed and error
// payloads must not be appended.
func (c *Context) responseCommitted() bool {
	return c.writermem.Committed() || c.writermem.Written()
}
