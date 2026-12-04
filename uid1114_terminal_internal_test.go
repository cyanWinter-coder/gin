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
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errUID1114InternalBroken is the white-box simulated write failure.
var errUID1114InternalBroken = errors.New("uid1114 internal: simulated broken connection")

// uid1114CountingHeaderWriter counts calls to the underlying WriteHeader so
// tests can prove the header commit happens at most once.
type uid1114CountingHeaderWriter struct {
	*httptest.ResponseRecorder
	writeHeaderCalls int
}

func newUID1114CountingHeaderWriter() *uid1114CountingHeaderWriter {
	return &uid1114CountingHeaderWriter{ResponseRecorder: httptest.NewRecorder()}
}

func (w *uid1114CountingHeaderWriter) WriteHeader(code int) {
	w.writeHeaderCalls++
	w.ResponseRecorder.WriteHeader(code)
}

func TestUID1114TerminalStateFirstSettlementWins(t *testing.T) {
	var ts terminalState
	ts.begin()

	assert.False(t, ts.Settled())
	assert.Equal(t, terminalOpen, ts.Kind())

	require.True(t, ts.settle(terminalRecovered, errors.New("first")))
	assert.True(t, ts.Settled())
	assert.Equal(t, terminalRecovered, ts.Kind())
	assert.EqualError(t, ts.Cause(), "first")

	// Later triggers (abort / write failure / normal completion) cannot move
	// the unique terminal state or overwrite the cause.
	assert.False(t, ts.settle(terminalAborted, nil))
	assert.False(t, ts.settle(terminalWriteFailed, errors.New("second")))
	assert.False(t, ts.settle(terminalCompleted, nil))
	assert.Equal(t, terminalRecovered, ts.Kind())
	assert.EqualError(t, ts.Cause(), "first")

	// begin resets the coordinator for the next pooled request.
	ts.begin()
	assert.Equal(t, terminalOpen, ts.Kind())
	assert.False(t, ts.finalized.Load())
	assert.Nil(t, ts.Cause())
}

func TestUID1114ClassifyRecoveredPanic(t *testing.T) {
	epipeOp := &net.OpError{Op: "write", Err: &os.SyscallError{Err: syscall.EPIPE}}
	resetOp := &net.OpError{Op: "write", Err: &os.SyscallError{Err: syscall.ECONNRESET}}

	tests := []struct {
		name      string
		rec       any
		wantGone  bool
		wantCause string
	}{
		{name: "wrapped canceled", rec: fmt.Errorf("x: %w", context.Canceled), wantGone: true, wantCause: context.Canceled.Error()},
		{name: "deadline", rec: context.DeadlineExceeded, wantGone: true, wantCause: context.DeadlineExceeded.Error()},
		{name: "net closed", rec: net.ErrClosed, wantGone: true, wantCause: net.ErrClosed.Error()},
		{name: "epipe", rec: epipeOp, wantGone: true, wantCause: "broken pipe"},
		{name: "econnreset", rec: resetOp, wantGone: true, wantCause: "connection reset by peer"},
		{name: "abort handler", rec: http.ErrAbortHandler, wantGone: true, wantCause: http.ErrAbortHandler.Error()},
		{name: "plain error", rec: errors.New("real server bug"), wantGone: false, wantCause: "real server bug"},
		{name: "string panic", rec: "boom", wantGone: false, wantCause: "boom"},
		{name: "integer panic", rec: 42, wantGone: false, wantCause: "42"},
		{name: "nil", rec: nil, wantGone: false, wantCause: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gone, err := classifyRecoveredPanic(tt.rec)
			assert.Equal(t, tt.wantGone, gone)
			if tt.wantCause == "" {
				assert.Nil(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantCause)
		})
	}
}

func TestUID1114ResponseWriterFailureLatchAndSuppression(t *testing.T) {
	underlying := newUID1114FailWriterInternal(3, errUID1114InternalBroken)
	rw := &responseWriter{}
	rw.reset(underlying)

	// Fresh writer state.
	assert.False(t, rw.Committed())
	assert.False(t, rw.Written())
	assert.Equal(t, noWritten, rw.Size())
	require.NoError(t, rw.WriteError())

	// First write crosses the limit: "hel" accepted, failure latched.
	n, err := rw.Write([]byte("hello"))
	require.ErrorIs(t, err, errUID1114InternalBroken)
	assert.Equal(t, 3, n)
	assert.Equal(t, 3, rw.Size())
	assert.True(t, rw.Committed())
	require.ErrorIs(t, rw.WriteError(), errUID1114InternalBroken)
	assert.Equal(t, "hel", underlying.Body.String())

	// Poisoned: further writes are discarded without touching the underlying
	// writer and return the latched error.
	n, err = rw.Write([]byte("world"))
	assert.Zero(t, n)
	require.ErrorIs(t, err, errUID1114InternalBroken)
	sn, err := rw.WriteString("!")
	assert.Zero(t, sn)
	require.ErrorIs(t, err, errUID1114InternalBroken)
	assert.Equal(t, 1, underlying.calls, "later writes must not reach the underlying writer")
	assert.Equal(t, "hel", underlying.Body.String())
	assert.Equal(t, 3, rw.Size(), "size keeps counting accepted bytes only")

	// markFailed keeps the first failure.
	rw.markFailed(errors.New("later"))
	require.ErrorIs(t, rw.WriteError(), errUID1114InternalBroken)

	// reset returns to pristine state for pool reuse.
	rw.reset(httptest.NewRecorder())
	assert.False(t, rw.Committed())
	require.NoError(t, rw.WriteError())
	assert.Equal(t, noWritten, rw.Size())
}

// uid1114FailWriterInternal is the white-box counterpart of the external
// failing writer (kept separate so package gin tests do not depend on the
// external test package's helper).
type uid1114FailWriterInternal struct {
	*httptest.ResponseRecorder
	limit    int
	accepted int
	calls    int
	err      error
}

func newUID1114FailWriterInternal(limit int, err error) *uid1114FailWriterInternal {
	return &uid1114FailWriterInternal{ResponseRecorder: httptest.NewRecorder(), limit: limit, err: err}
}

func (w *uid1114FailWriterInternal) Write(p []byte) (int, error) {
	w.calls++
	if w.accepted >= w.limit {
		return 0, w.err
	}
	room := w.limit - w.accepted
	if len(p) > room {
		p = p[:room]
	}
	n, _ := w.ResponseRecorder.Write(p)
	w.accepted += n
	if w.accepted >= w.limit {
		return n, w.err
	}
	return n, nil
}

func TestUID1114AbortLocksSelectedStatusOnce(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	// Selecting a status does not commit yet.
	c.Status(http.StatusUnauthorized)
	assert.Equal(t, http.StatusUnauthorized, c.Writer.Status())
	assert.False(t, c.Writer.Written())
	assert.Equal(t, http.StatusOK, rec.Code, "recorder default code until header flush")

	// Abort commits the chosen non-default status as the terminal response.
	c.Abort()
	assert.True(t, c.Writer.Written())
	assert.True(t, c.writermem.Committed())
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, terminalAborted, c.term.Kind())

	// Repeated abort / status attempts cannot change the committed outcome.
	c.Abort()
	c.Status(http.StatusInternalServerError)
	assert.Equal(t, http.StatusUnauthorized, c.Writer.Status(), "stored status stays the committed one")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, terminalAborted, c.term.Kind(), "terminal state is not re-settled")
}

func TestUID1114AbortWithoutStatusLeavesResponseUncommitted(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	c.Abort()
	assert.False(t, c.Writer.Written(), "plain abort with default status must not eagerly commit")
	assert.False(t, c.writermem.Committed())
	assert.Equal(t, terminalAborted, c.term.Kind())

	// An outer error handler can still choose and write the final response.
	c.JSON(http.StatusBadGateway, H{"error": "upstream"})
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Contains(t, rec.Body.String(), "upstream")
}

func TestUID1114FinalizeRunsHeaderCommitAtMostOnce(t *testing.T) {
	cw := newUID1114CountingHeaderWriter()
	c, _ := CreateTestContext(cw)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Status(http.StatusAccepted)

	// Simulate the request boundary finalization being invoked repeatedly
	// (normal return plus defensive/re-entrant cleanup).
	for i := 0; i < 5; i++ {
		c.finalize()
	}

	assert.True(t, c.term.finalized.Load())
	assert.Equal(t, terminalCompleted, c.term.Kind()) // no abort, no write error
	assert.Equal(t, 1, cw.writeHeaderCalls, "underlying WriteHeader must be called exactly once")
	assert.Equal(t, http.StatusAccepted, cw.Code)
}

func TestUID1114FinalizeClassifiesAbortAndWriteFailure(t *testing.T) {
	t.Run("aborted", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		c.Status(http.StatusForbidden)
		c.Abort()
		c.finalize()
		assert.Equal(t, terminalAborted, c.term.Kind())
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("write failed", func(t *testing.T) {
		fw := newUID1114FailWriterInternal(0, errUID1114InternalBroken)
		c, _ := CreateTestContext(fw)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		_, _ = c.Writer.Write([]byte("x"))
		require.ErrorIs(t, c.writermem.WriteError(), errUID1114InternalBroken)
		c.finalize()
		assert.Equal(t, terminalWriteFailed, c.term.Kind())
		assert.ErrorIs(t, c.term.Cause(), errUID1114InternalBroken)
	})
}

// TestUID1114RecoveryCommittedPanicLatchesAndRecordsOnce drives the Recovery
// middleware directly through a context whose response is already committed,
// using the default handler: the committed status/body are preserved and the
// panic error is attached to c.Errors exactly once.
func TestUID1114RecoveryCommittedPanicLatchesAndRecordsOnce(t *testing.T) {
	var logBuf strings.Builder
	rec := httptest.NewRecorder()
	c, _ := CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/panic-after-commit", nil)

	// Build the same chain shape the engine uses: Recovery middleware wrapping
	// a terminal handler that commits 200 and panics.
	recovery := RecoveryWithWriter(&logBuf)
	c.handlers = HandlersChain{recovery, func(c *Context) {
		c.String(http.StatusOK, "partial")
		panic("uid1114-whitebox-panic")
	}}
	c.index = -1

	require.NotPanics(t, func() {
		c.Next()
	})

	assert.Equal(t, http.StatusOK, rec.Code, "committed status preserved")
	assert.Equal(t, "partial", rec.Body.String(), "default recovery must not append a body")
	require.Len(t, c.Errors, 1, "root panic recorded exactly once")
	assert.EqualError(t, c.Errors[0].Err, "uid1114-whitebox-panic")
	assert.Contains(t, logBuf.String(), "panic recovered")
	assert.True(t, c.writermem.WriteError() != nil, "committed panic latches the writer")
	assert.Equal(t, terminalRecovered, c.term.Kind())

	// A late error render is suppressed.
	c.JSON(http.StatusInternalServerError, H{"error": "late"})
	assert.Equal(t, "partial", rec.Body.String())
	assert.Len(t, c.Errors, 1, "suppressed late render must not duplicate errors")
}
