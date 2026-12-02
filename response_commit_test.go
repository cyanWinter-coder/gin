// Copyright 2026 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errCommitTestBroken is the synthetic write failure used by the writer
// hardening tests (stands in for a broken pipe / connection reset).
var errCommitTestBroken = errors.New("gin test: simulated broken connection")

// brokenCommitWriter is an http.ResponseWriter that accepts up to limit bytes
// across all Write calls and then fails every subsequent write with err. When
// a single Write would cross the limit it returns the accepted prefix together
// with err, mirroring a partial write followed by a connection failure.
type brokenCommitWriter struct {
	header   http.Header
	buf      bytes.Buffer
	limit    int
	accepted int
	calls    int
	err      error
}

func newBrokenCommitWriter(limit int, err error) *brokenCommitWriter {
	return &brokenCommitWriter{header: http.Header{}, limit: limit, err: err}
}

func (w *brokenCommitWriter) Header() http.Header { return w.header }

func (w *brokenCommitWriter) WriteHeader(int) {}

func (w *brokenCommitWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.accepted >= w.limit {
		return 0, w.err
	}
	if room := w.limit - w.accepted; len(p) > room {
		p = p[:room]
	}
	n, _ := w.buf.Write(p)
	w.accepted += n
	if w.accepted >= w.limit {
		return n, w.err
	}
	return n, nil
}

// failingCommitReader returns a prefix together with a read error on its first
// Read and the error afterwards, modelling a stream whose source fails midway.
type failingCommitReader struct {
	prefix []byte
	err    error
	done   bool
}

func (r *failingCommitReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	r.done = true
	n := copy(p, r.prefix)
	return n, r.err
}

func TestResponseWriterCommitStateLifecycle(t *testing.T) {
	rec := httptest.NewRecorder()
	rw := &responseWriter{}
	rw.reset(rec)
	w := ResponseWriter(rw)

	// Fresh writer: nothing committed, no failure, historical sentinel state.
	assert.False(t, w.Committed())
	assert.False(t, w.Written())
	assert.Equal(t, noWritten, w.Size())
	require.NoError(t, w.WriteError())

	// Storing a status code does not commit the headers yet. The recorder's
	// Code defaults to 200, so assert the stored 202 has not reached it.
	w.WriteHeader(http.StatusAccepted)
	assert.Equal(t, http.StatusAccepted, w.Status())
	assert.False(t, w.Committed())
	assert.False(t, w.Written())
	assert.NotEqual(t, http.StatusAccepted, rec.Code)

	// Flushing the header commits it.
	w.WriteHeaderNow()
	assert.True(t, w.Committed())
	assert.True(t, w.Written())
	assert.Equal(t, 0, w.Size())
	assert.Equal(t, http.StatusAccepted, rec.Code)

	// Body writes update size and keep the committed/failure observables.
	n, err := w.Write([]byte("ok"))
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Equal(t, 2, w.Size())
	assert.True(t, w.Committed())
	require.NoError(t, w.WriteError())
	assert.Equal(t, "ok", rec.Body.String())

	// Reset returns the writer to the pristine state.
	rw.reset(httptest.NewRecorder())
	assert.False(t, rw.Committed())
	require.NoError(t, rw.WriteError())
	assert.Equal(t, noWritten, rw.Size())
	assert.Equal(t, defaultStatus, rw.Status())
}

func TestResponseWriterWriteFailureLatchesAndStops(t *testing.T) {
	underlying := newBrokenCommitWriter(3, errCommitTestBroken)
	rw := &responseWriter{}
	rw.reset(underlying)
	w := ResponseWriter(rw)

	// First write crosses the 3-byte limit: the underlying accepts "hel" and
	// reports the simulated connection error.
	n, err := w.Write([]byte("hello"))
	require.ErrorIs(t, err, errCommitTestBroken)
	assert.Equal(t, 3, n)
	assert.Equal(t, 3, w.Size())
	assert.True(t, w.Committed())
	require.ErrorIs(t, w.WriteError(), errCommitTestBroken)
	assert.Equal(t, "hel", underlying.buf.String())

	// The writer is now poisoned: further writes are stopped and return the
	// latched error without touching the underlying connection.
	n, err = w.Write([]byte("world"))
	assert.Equal(t, 0, n)
	require.ErrorIs(t, err, errCommitTestBroken)
	require.ErrorIs(t, w.WriteError(), errCommitTestBroken)

	sn, err := w.WriteString("!")
	assert.Equal(t, 0, sn)
	require.ErrorIs(t, err, errCommitTestBroken)

	assert.Equal(t, 1, underlying.calls, "later writes must not reach the underlying writer")
	assert.Equal(t, "hel", underlying.buf.String(), "no error payload may be appended")
	assert.Equal(t, 3, w.Size(), "size must keep counting only accepted bytes")
}

func TestResponseWriterHealthyWritesAreNotLatched(t *testing.T) {
	rec := httptest.NewRecorder()
	w := ResponseWriter(&responseWriter{})
	w.(*responseWriter).reset(rec)

	for _, payload := range []string{"one", "two"} {
		n, err := w.WriteString(payload)
		require.NoError(t, err)
		assert.Equal(t, len(payload), n)
	}
	require.NoError(t, w.WriteError())
	assert.True(t, w.Committed())
	assert.Equal(t, "onetwo", rec.Body.String())
}

// TestContextRenderReadFailurePoisonWriter reproduces the "200 already sent,
// then an error response is appended" corruption for a reader that fails
// midway through DataFromReader. After the failed render the writer is marked
// failed and the follow-up c.JSON(500, ...) error payload is dropped.
func TestContextRenderReadFailurePoisonWriter(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/download", nil)

	reader := &failingCommitReader{prefix: []byte("PART"), err: errCommitTestBroken}
	c.DataFromReader(http.StatusOK, -1, "application/octet-stream", reader, nil)

	// The prefix was sent with the committed 200 status...
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "PART", rec.Body.String())
	assert.True(t, c.Writer.Committed())
	require.ErrorIs(t, c.Writer.WriteError(), errCommitTestBroken)
	assert.Len(t, c.Errors, 1, "the root read failure is recorded exactly once")

	// ...and the conventional "write an error response afterwards" pattern must
	// not append anything to the truncated body nor change the committed code.
	c.JSON(http.StatusInternalServerError, map[string]string{"error": "boom"})

	assert.Equal(t, http.StatusOK, rec.Code, "committed status cannot be overridden")
	assert.Equal(t, "PART", rec.Body.String(), "late error JSON must not be appended")
	assert.NotContains(t, rec.Body.String(), "boom")
	require.ErrorIs(t, c.Writer.WriteError(), errCommitTestBroken, "first failure is preserved")
	assert.Len(t, c.Errors, 1, "suppressed late writes must not duplicate the recorded failure")
}

// TestContextRenderReadFailurePoisonThroughWrapper verifies the poisoning
// reaches the canonical writer even when middleware replaces c.Writer with a
// wrapper that embeds the gin ResponseWriter interface (the common wrapping
// pattern, same shape as the repo's interceptedWriter).
func TestContextRenderReadFailurePoisonThroughWrapper(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/download", nil)

	// Standard middleware wrapper: embeds the gin writer, overrides only
	// WriteHeader; Write is promoted to the underlying *responseWriter.
	wrapped := interceptedWriter{ResponseWriter: c.Writer, b: bytes.NewBuffer(nil)}
	c.Writer = wrapped

	reader := &failingCommitReader{prefix: []byte("PART"), err: errCommitTestBroken}
	c.DataFromReader(http.StatusOK, -1, "application/octet-stream", reader, nil)

	assert.Equal(t, "PART", rec.Body.String())
	require.ErrorIs(t, c.Writer.WriteError(), errCommitTestBroken,
		"the wrapper-promoted observer must see the latched failure")

	// Late error handling through the wrapper must be suppressed as well.
	c.JSON(http.StatusInternalServerError, map[string]string{"error": "boom"})
	assert.Equal(t, "PART", rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "boom")
}

// TestContextRenderWriteFailureSuppressesLateErrorResponse covers the same
// guarantee when the failure originates from the underlying connection write.
func TestContextRenderWriteFailureSuppressesLateErrorResponse(t *testing.T) {
	underlying := newBrokenCommitWriter(0, errCommitTestBroken)
	c, _ := CreateTestContext(underlying)
	c.Request = httptest.NewRequest(http.MethodGet, "/download", nil)

	c.DataFromReader(http.StatusOK, int64(len("hello")), "text/plain", strings.NewReader("hello"), nil)

	assert.True(t, c.Writer.Committed())
	require.ErrorIs(t, c.Writer.WriteError(), errCommitTestBroken)
	assert.Equal(t, 1, underlying.calls, "the copy attempted the body write once")

	// Late error handling via String/JSON must be suppressed at the writer.
	c.String(http.StatusInternalServerError, "error: %s", "boom")
	c.JSON(http.StatusInternalServerError, map[string]string{"error": "boom"})

	assert.Equal(t, 1, underlying.calls, "suppressed writes must not reach the connection")
	assert.Empty(t, underlying.buf.String())
	assert.Len(t, c.Errors, 1, "the root write failure is recorded exactly once")
}

// TestContextStreamStopsOnWriteError verifies Stream terminates (and reports
// client-gone semantics) as soon as a chunk write latches a failure, rather
// than looping or letting later chunks/error content through.
func TestContextStreamStopsOnWriteError(t *testing.T) {
	underlying := newBrokenCommitWriter(0, errCommitTestBroken)
	c, _ := CreateTestContext(underlying)
	c.Request = httptest.NewRequest(http.MethodGet, "/stream", nil)

	steps := 0
	gone := c.Stream(func(w io.Writer) bool {
		steps++
		_, _ = w.Write([]byte("chunk"))
		return true // the step wants to keep streaming
	})

	assert.True(t, gone, "a failed stream is reported as disconnected")
	assert.Equal(t, 1, steps, "Stream must stop after the first failed write")
	require.ErrorIs(t, c.Writer.WriteError(), errCommitTestBroken)
	assert.NotEmpty(t, c.Errors, "the write failure is observable on the context")
}

// TestContextStreamHealthyCompletionKeepsContract ensures the existing
// Stream boolean contract is unchanged for healthy streams.
func TestContextStreamHealthyCompletionKeepsContract(t *testing.T) {
	rec := CreateTestResponseRecorder()
	c, _ := CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/stream", nil)

	var calls int
	keep := c.Stream(func(w io.Writer) bool {
		calls++
		_, err := w.Write([]byte("x"))
		require.NoError(t, err)
		return calls < 3
	})

	assert.False(t, keep, "returning false from the step ends the stream normally")
	assert.Equal(t, 3, calls)
	assert.Equal(t, "xxx", rec.Body.String())
	require.NoError(t, c.Writer.WriteError())
}

// TestResponseWriterCommittedAfterHijack ensures hijacking marks the writer
// committed (the connection is taken over) without changing the hijack rules.
func TestResponseWriterCommittedAfterHijack(t *testing.T) {
	hijacker := &mockHijacker{ResponseRecorder: httptest.NewRecorder()}
	rw := &responseWriter{}
	rw.reset(hijacker)
	w := ResponseWriter(rw)

	assert.False(t, w.Committed())
	conn, buf, err := w.Hijack()
	require.NoError(t, err)
	assert.Nil(t, conn)
	assert.Nil(t, buf)
	assert.True(t, hijacker.hijacked)
	assert.True(t, w.Committed(), "successful hijack commits the writer")
}

// TestContextStreamJSONWriteFailure models streaming JSON (for example a
// JSON-array/NDJSON feed encoded chunk by chunk) hitting a dead connection
// mid-encode: the encoder surfaces the write error, the writer latches it and
// Stream stops with the disconnected verdict.
func TestContextStreamJSONWriteFailure(t *testing.T) {
	underlying := newBrokenCommitWriter(0, errCommitTestBroken)
	c, _ := CreateTestContext(underlying)
	c.Request = httptest.NewRequest(http.MethodGet, "/events", nil)

	var encodeErr error
	gone := c.Stream(func(w io.Writer) bool {
		enc := json.NewEncoder(w)
		encodeErr = enc.Encode(map[string]any{"seq": 1})
		return true // the producer would keep emitting events
	})

	assert.True(t, gone, "a failed streaming JSON connection is reported as gone")
	require.ErrorIs(t, encodeErr, errCommitTestBroken)
	require.ErrorIs(t, c.Writer.WriteError(), errCommitTestBroken)
	assert.True(t, c.Writer.Committed())
}
