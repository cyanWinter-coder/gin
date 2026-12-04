// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"bytes"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin/render"
)

// RenderOutcome classifies the observable result of a render operation.
type RenderOutcome int

const (
	// RenderSuccess means the representation was committed exactly once.
	RenderSuccess RenderOutcome = iota
	// RenderFailure means the representation could not be encoded and a
	// uniform safe error representation was committed instead (only possible
	// for non-streaming renderers, before any bytes reached the client).
	RenderFailure
	// RenderCancelled means the request context ended (client disconnect or
	// deadline) before the representation could be committed; nothing was
	// written.
	RenderCancelled
	// RenderStreamFailure means a streaming renderer failed after the
	// response had already been committed. The original status code and the
	// partial body are preserved and must not be rewritten.
	RenderStreamFailure
)

// RenderResult is the observable outcome of Context.RenderResult /
// Context.NegotiateResult. It is returned by value so it can live on the
// caller's stack; the only heap resource it references is the pooled
// encoding buffer. Release must be invoked once (it is idempotent) to
// return that buffer.
type RenderResult struct {
	// Outcome is the final classification of the render.
	Outcome RenderOutcome
	// Code is the HTTP status that was, or would have been, committed. For
	// RenderFailure it is the safe error status; for RenderStreamFailure it
	// is the original status the stream started with.
	Code int
	// Err is the encoding/transport error for failure outcomes, nil
	// otherwise. It is also attached to Context.Errors.
	Err error
	// Written reports whether any body byte reached the client.
	Written bool

	buf      *bytes.Buffer
	released bool
}

// Release returns the internally pooled encoding buffer, if any. It is
// idempotent and never panics, so callers can defer it unconditionally.
// Repeated calls do not accumulate pool entries.
func (r *RenderResult) Release() {
	if r == nil || r.released {
		return
	}
	r.released = true
	if r.buf != nil {
		render.ReleaseBuffer(r.buf)
		r.buf = nil
	}
}

// safeRenderErrorStatus is the status used when a buffered representation
// cannot be encoded before the response is committed.
const safeRenderErrorStatus = http.StatusInternalServerError

// safeRenderErrorMessage is the body of the uniform error representation.
// It intentionally does not leak encoder internals to the client; the
// original error stays available via Context.Errors and RenderResult.Err.
var safeRenderErrorMessage = http.StatusText(safeRenderErrorStatus) + "\n"

// errResponseAlreadyCommitted is recorded when a render would need to replace
// an already committed response, which the HTTP protocol forbids.
var errResponseAlreadyCommitted = errors.New("gin: response already committed, cannot rewrite")

// errRequestCancelled is recorded when the request context is done before a
// buffered representation could be committed.
var errRequestCancelled = errors.New("gin: request cancelled before response was committed")

// renderBuffered pre-encodes a PreRender into a pooled buffer and commits it
// exactly once per invocation. No status code or body is written until
// encoding succeeds (or a safe error representation takes its place).
func (c *Context) renderBuffered(code int, r render.PreRender) RenderResult {
	result := RenderResult{Code: code}

	// Statuses that forbid a body (204/304/1xx) do not encode anything: they
	// keep the selected Content-Type for compatibility and commit headers
	// only. This must happen before pre-rendering so a 204 never surfaces an
	// unrelated encoding error or an error Content-Length.
	if !bodyAllowedForStatus(code) {
		r.WriteContentType(c.Writer)
		c.Writer.WriteHeader(code)
		c.Writer.WriteHeaderNow()
		result.Outcome = RenderSuccess
		return result
	}

	if err := c.requestCancelled(); err != nil {
		c.recordRenderError(err)
		result.Outcome = RenderCancelled
		result.Err = err
		return result
	}

	buf := render.AcquireBuffer()
	result.buf = buf

	// Content-Type lands in the header map; the body lands in the buffer.
	// Neither touches the connection yet, so an encoding error leaves the
	// response fully replaceable.
	if err := r.PreRender(c.Writer, buf); err != nil {
		c.recordRenderError(err)
		c.commitSafeError(&result, err)
		return result
	}

	// Commit the status and the fully encoded body in one step. Note that
	// HEAD requests are deliberately not special-cased: gin writes the
	// representation as usual and the production http.Server strips the body
	// for HEAD itself, while httptest.ResponseRecorder keeps it, matching
	// historical behavior.
	if err := render.Commit(c.Writer, code, buf); err != nil {
		// A transport error at commit time means the connection is already
		// committed; preserve the original status and report rather than
		// attempt a rewrite.
		c.recordRenderError(err)
		result.Outcome = RenderStreamFailure
		result.Err = err
		result.Written = true
		return result
	}

	result.Outcome = RenderSuccess
	result.Written = buf.Len() > 0
	return result
}

// renderStreaming commits a StreamRender directly. The single commit point
// is the first write; once it happens a mid-stream failure stops further
// writes and is reported while the original status is retained.
func (c *Context) renderStreaming(code int, r render.StreamRender) RenderResult {
	result := RenderResult{Code: code}

	c.Writer.WriteHeader(code)

	if !bodyAllowedForStatus(code) {
		c.Writer.WriteHeaderNow()
		result.Outcome = RenderSuccess
		return result
	}

	if err := r.Render(c.Writer); err != nil {
		// Already committed: stop here, keep status and partial body.
		c.recordRenderError(err)
		result.Outcome = RenderStreamFailure
		result.Err = err
		result.Written = true
		return result
	}

	result.Outcome = RenderSuccess
	result.Written = c.Writer.Written()
	return result
}

// renderLegacy keeps the historical path for external Render implementations
// that neither PreRender nor StreamRender. It preserves the previous
// status/error semantics so third-party renderers are not broken.
func (c *Context) renderLegacy(code int, r render.Render) RenderResult {
	result := RenderResult{Code: code}
	c.Status(code)

	if !bodyAllowedForStatus(code) {
		r.WriteContentType(c.Writer)
		c.Writer.WriteHeaderNow()
		result.Outcome = RenderSuccess
		return result
	}

	if err := r.Render(c.Writer); err != nil {
		_ = c.Error(err)
		c.Abort()
		result.Outcome = RenderFailure
		result.Err = err
		result.Written = c.Writer.Written()
		return result
	}

	result.Outcome = RenderSuccess
	result.Written = c.Writer.Written()
	return result
}

// commitSafeError replaces a failed, still-uncommitted representation with a
// uniform plain-text error response. If the response has already been
// committed by an earlier write, rewriting is impossible, so the original
// status is retained and the failure is reported as a stream failure.
func (c *Context) commitSafeError(result *RenderResult, cause error) {
	c.Abort()

	// A cancelled context cannot transport a replacement response.
	if err := c.requestCancelled(); err != nil {
		result.Outcome = RenderCancelled
		result.Err = errors.Join(cause, err)
		c.recordRenderError(err)
		return
	}

	if c.Writer.Written() {
		// The response is already committed: never attempt a rewrite. Keep
		// the original status code and partial body intact.
		result.Outcome = RenderStreamFailure
		result.Code = c.Writer.Status()
		result.Err = errors.Join(cause, errResponseAlreadyCommitted)
		result.Written = true
		return
	}

	if err := render.WriteSafeError(c.Writer, safeRenderErrorStatus, safeRenderErrorMessage); err != nil {
		c.recordRenderError(err)
		result.Outcome = RenderStreamFailure
		result.Err = errors.Join(cause, err)
		result.Written = true
		return
	}

	result.Outcome = RenderFailure
	result.Code = safeRenderErrorStatus
	result.Err = cause
	result.Written = true
}

// recordRenderError attaches the error to the request error list and stops
// the handler chain, mirroring the historical Render behavior.
func (c *Context) recordRenderError(err error) {
	_ = c.Error(err)
	c.Abort()
}

// requestCancelled returns a non-nil error when the client has disconnected
// or the request deadline has passed.
func (c *Context) requestCancelled() error {
	if c.Request == nil || c.Request.Context() == nil {
		return nil
	}
	if err := c.Request.Context().Err(); err != nil {
		return errors.Join(errRequestCancelled, err)
	}
	return nil
}
