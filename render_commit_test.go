// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"bytes"
	"context"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin/render"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingReader returns errBrokenReader from its first Read call.
type failingReader struct {
	once sync.Once
}

var errBrokenReader = errors.New("broken reader")

func (f *failingReader) Read(p []byte) (int, error) {
	f.once.Do(func() {})
	return 0, errBrokenReader
}

// TestRenderResultJSONSuccess covers the observable success outcome of a
// buffered representation.
func TestRenderResultJSONSuccess(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	result := c.RenderResult(http.StatusCreated, render.JSON{Data: H{"foo": "bar"}})
	defer result.Release()

	assert.Equal(t, RenderSuccess, result.Outcome)
	assert.Equal(t, http.StatusCreated, result.Code)
	require.NoError(t, result.Err)
	assert.True(t, result.Written)
	assert.Equal(t, http.StatusCreated, w.Code)
	assert.JSONEq(t, `{"foo":"bar"}`, w.Body.String())
	assert.Equal(t, "application/json; charset=utf-8", w.Header().Get("Content-Type"))
}

// TestRenderResultEncodingFailureReturnsSafeError verifies that a non-streaming
// encoding failure never commits the intended status/body and is replaced by a
// single uniform error representation.
func TestRenderResultEncodingFailureReturnsSafeError(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	result := c.RenderResult(http.StatusOK, render.JSON{Data: make(chan int)})
	defer result.Release()

	assert.Equal(t, RenderFailure, result.Outcome)
	assert.Equal(t, http.StatusInternalServerError, result.Code)
	require.Error(t, result.Err)
	assert.True(t, result.Written)

	// Exactly one commit: the recorder saw a single status, no trace of the
	// intended 200 or a partial JSON body.
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Equal(t, "text/plain; charset=utf-8", w.Header().Get("Content-Type"))
	assert.Equal(t, "Internal Server Error\n", w.Body.String())
	assert.True(t, c.IsAborted())
	require.Len(t, c.Errors, 1)
	assert.Equal(t, result.Err, c.Errors[0].Err)
}

// TestRenderResultFailureClearsStaleContentLength verifies the safe error
// representation never inherits a stale Content-Length that described the
// representation that failed to encode.
func TestRenderResultFailureClearsStaleContentLength(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	// Simulate a handler (or upstream middleware) presetting a length for
	// the intended body.
	c.Header("Content-Length", "99999")

	result := c.RenderResult(http.StatusOK, render.JSON{Data: make(chan int)})
	defer result.Release()

	assert.Equal(t, RenderFailure, result.Outcome)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	// The stale length must not survive into the error response.
	assert.NotEqual(t, "99999", w.Header().Get("Content-Length"))
	assert.Equal(t, "Internal Server Error\n", w.Body.String())
}

// TestRenderResultNegotiationEncodingFailure verifies NegotiateResult shares
// the single-commit guarantee for every offered representation.
func TestRenderResultNegotiationEncodingFailure(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Request.Header.Set("Accept", MIMEJSON)

	result := c.NegotiateResult(http.StatusOK, Negotiate{
		Offered: []string{MIMEJSON},
		Data:    make(chan int),
	})
	defer result.Release()

	assert.Equal(t, RenderFailure, result.Outcome)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Equal(t, "text/plain; charset=utf-8", w.Header().Get("Content-Type"))
	assert.Equal(t, "Internal Server Error\n", w.Body.String())
}

// TestRenderResultNotAcceptable keeps the historical 406 negotiation outcome
// observable.
func TestRenderResultNotAcceptable(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Request.Header.Set("Accept", MIMEPOSTForm)

	result := c.NegotiateResult(http.StatusOK, Negotiate{Offered: []string{MIMEJSON}})
	defer result.Release()

	assert.Equal(t, RenderFailure, result.Outcome)
	assert.Equal(t, http.StatusNotAcceptable, result.Code)
	require.Error(t, result.Err)
	assert.Equal(t, http.StatusNotAcceptable, w.Code)
	assert.True(t, c.IsAborted())
}

// TestRenderResultPreservesExistingContentType ensures a Content-Type set by
// the handler is not overwritten by the renderer.
func TestRenderResultPreservesExistingContentType(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Header("Content-Type", "application/vnd.api+json")

	result := c.RenderResult(http.StatusOK, render.JSON{Data: H{"foo": "bar"}})
	defer result.Release()

	assert.Equal(t, RenderSuccess, result.Outcome)
	assert.Equal(t, "application/vnd.api+json", w.Header().Get("Content-Type"))
	assert.JSONEq(t, `{"foo":"bar"}`, w.Body.String())
}

// TestRenderResultNoContent verifies 204 commits headers only, carries no
// error length and never invokes the encoder.
func TestRenderResultNoContent(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	result := c.RenderResult(http.StatusNoContent, render.JSON{Data: make(chan int)})
	defer result.Release()

	assert.Equal(t, RenderSuccess, result.Outcome)
	assert.Equal(t, http.StatusNoContent, w.Code)
	assert.Empty(t, w.Body.String())
	assert.Empty(t, w.Header().Get("Content-Length"))
	assert.Equal(t, "application/json; charset=utf-8", w.Header().Get("Content-Type"))
	assert.Empty(t, c.Errors)
}

// TestRenderResultNotModified verifies 304 commits headers only.
func TestRenderResultNotModified(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	result := c.RenderResult(http.StatusNotModified, render.XML{Data: H{"foo": "bar"}})
	defer result.Release()

	assert.Equal(t, RenderSuccess, result.Outcome)
	assert.Equal(t, http.StatusNotModified, w.Code)
	assert.Empty(t, w.Body.String())
	assert.Empty(t, c.Errors)
}

// TestRenderResultHeadKeepsRepresentation verifies HEAD compatibility: gin
// writes the representation as usual and the http.Server strips the body.
func TestRenderResultHeadKeepsRepresentation(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodHead, "/", nil)

	result := c.RenderResult(http.StatusOK, render.JSON{Data: H{"foo": "bar"}})
	defer result.Release()

	assert.Equal(t, RenderSuccess, result.Outcome)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"foo":"bar"}`, w.Body.String())
	assert.Equal(t, "application/json; charset=utf-8", w.Header().Get("Content-Type"))
}

// TestRenderResultStringAndHTML cover text and html representations.
func TestRenderResultStringAndHTML(t *testing.T) {
	w := httptest.NewRecorder()
	c, router := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	tmpl := template.Must(template.New("t").Parse(`Hello {{.name}}`))
	router.SetHTMLTemplate(tmpl)

	result := c.RenderResult(http.StatusOK, render.String{Format: "hi %s", Data: []any{"gin"}})
	defer result.Release()
	assert.Equal(t, RenderSuccess, result.Outcome)
	assert.Equal(t, "hi gin", w.Body.String())

	w2 := httptest.NewRecorder()
	c2, router2 := CreateTestContext(w2)
	c2.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	router2.SetHTMLTemplate(tmpl)
	result2 := c2.RenderResult(http.StatusOK, router2.HTMLRender.Instance("t", H{"name": "gin"}))
	defer result2.Release()
	assert.Equal(t, RenderSuccess, result2.Outcome)
	assert.Equal(t, "Hello gin", w2.Body.String())
}

// TestRenderResultStreamFailurePreservesStatus verifies that a mid-stream
// failure stops further writes and retains the original status instead of
// appending an error page.
func TestRenderResultStreamFailurePreservesStatus(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	result := c.RenderResult(http.StatusOK, render.Reader{
		ContentType:   "application/octet-stream",
		ContentLength: -1,
		Reader:        &failingReader{},
	})
	defer result.Release()

	assert.Equal(t, RenderStreamFailure, result.Outcome)
	assert.Equal(t, http.StatusOK, result.Code)
	require.ErrorIs(t, result.Err, errBrokenReader)
	assert.True(t, result.Written)
	// Original status preserved; no error page appended.
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/octet-stream", w.Header().Get("Content-Type"))
	assert.Empty(t, w.Body.String())
	assert.True(t, c.IsAborted())
}

// TestRenderResultStreamSuccess verifies the streaming success path.
func TestRenderResultStreamSuccess(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	result := c.RenderResult(http.StatusOK, render.Reader{
		ContentType:   "text/plain",
		ContentLength: 5,
		Reader:        strings.NewReader("hello"),
	})
	defer result.Release()

	assert.Equal(t, RenderSuccess, result.Outcome)
	assert.Equal(t, "hello", w.Body.String())
	assert.Equal(t, "5", w.Header().Get("Content-Length"))
}

// TestRenderResultCancelled verifies that a cancelled request is reported as
// a cancellation without committing anything.
func TestRenderResultCancelled(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)

	result := c.RenderResult(http.StatusOK, render.JSON{Data: H{"foo": "bar"}})
	defer result.Release()

	assert.Equal(t, RenderCancelled, result.Outcome)
	require.Error(t, result.Err)
	assert.False(t, result.Written)
	assert.Equal(t, http.StatusOK, w.Code) // nothing committed; recorder stays at default 200
	assert.Empty(t, w.Body.String())
	assert.True(t, c.IsAborted())
}

// TestRenderResultCancellationDuringFailure verifies that when encoding fails
// on an already-cancelled request, the safe error page cannot be sent and the
// outcome is reported as cancellation rather than a rewrite.
func TestRenderResultCancellationDuringFailure(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)

	result := c.RenderResult(http.StatusOK, render.JSON{Data: make(chan int)})
	defer result.Release()

	assert.Equal(t, RenderCancelled, result.Outcome)
	require.Error(t, result.Err)
	assert.Empty(t, w.Body.String())
}

// TestRenderResultReleaseIsIdempotent verifies repeated Release calls do not
// return the same buffer to the pool twice.
func TestRenderResultReleaseIsIdempotent(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	result := c.RenderResult(http.StatusOK, render.JSON{Data: H{"foo": "bar"}})
	buf := result.buf
	require.NotNil(t, buf)

	result.Release()
	assert.Nil(t, result.buf)
	assert.True(t, result.released)

	// Repeated releases must not re-pool the buffer.
	result.Release()
	result.Release()
	assert.Nil(t, result.buf)
}

// TestRenderBufferPoolReuse verifies the pool's deterministic contract:
// acquired buffers are always reset, and nil/repeated releases are safe.
// sync.Pool does not guarantee returning the same pointer (it may be garbage
// collected), so pointer identity is deliberately not asserted.
func TestRenderBufferPoolReuse(t *testing.T) {
	for range 10 {
		buf := render.AcquireBuffer()
		_, err := buf.WriteString("payload")
		require.NoError(t, err)
		render.ReleaseBuffer(buf)

		again := render.AcquireBuffer()
		assert.Zero(t, again.Len(), "acquired buffer must be reset")
		render.ReleaseBuffer(again)
	}

	render.ReleaseBuffer(nil)
}

// TestRenderBufferPoolOversizedRelease verifies releasing an oversized
// buffer is safe and drops it rather than re-pooling; the size limit is a
// fixed capacity contract (sync.Pool retention is otherwise non-deterministic).
func TestRenderBufferPoolOversizedRelease(t *testing.T) {
	small := render.AcquireBuffer()
	require.NoError(t, small.WriteByte(1))
	assert.LessOrEqual(t, small.Cap(), 32<<10)
	render.ReleaseBuffer(small)

	large := render.AcquireBuffer()
	_, err := large.Write(make([]byte, 64<<10))
	require.NoError(t, err)
	assert.Greater(t, large.Cap(), 32<<10)
	// Releasing an oversized buffer is safe and drops it rather than pooling.
	assert.NotPanics(t, func() { render.ReleaseBuffer(large) })
	render.ReleaseBuffer(nil)
}

// TestRenderResultLegacyRenderer verifies external Render implementations
// keep the historical error semantics.
func TestRenderResultLegacyRenderer(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	result := c.RenderResult(http.StatusOK, &TestRender{})
	defer result.Release()

	assert.Equal(t, RenderFailure, result.Outcome)
	require.ErrorIs(t, result.Err, errTestRender)
	assert.Equal(t, errorMsgs{&Error{Err: errTestRender, Type: 1}}, c.Errors)
	assert.True(t, c.IsAborted())
}

// TestRenderResultCommittedResponseNotRewritten verifies that after the
// response is committed, a subsequent failing buffered render cannot rewrite
// the status; the first response stays intact.
func TestRenderResultCommittedResponseNotRewritten(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	first := c.RenderResult(http.StatusCreated, render.JSON{Data: H{"ok": true}})
	first.Release()
	assert.Equal(t, http.StatusCreated, w.Code)

	// A second render fails to encode while the first response is already
	// committed. A safe-error page cannot reach the client, so the failure
	// is reported as a stream failure while the original response is kept.
	second := c.RenderResult(http.StatusOK, render.JSON{Data: make(chan int)})
	defer second.Release()

	assert.Equal(t, RenderStreamFailure, second.Outcome)
	assert.Equal(t, http.StatusCreated, second.Code)
	require.Error(t, second.Err)
	// The committed response is untouched.
	assert.Equal(t, http.StatusCreated, w.Code)
	assert.JSONEq(t, `{"ok":true}`, w.Body.String())
	assert.Equal(t, "application/json; charset=utf-8", w.Header().Get("Content-Type"))
}

// TestRenderResultAllRepresentations verifies each buffered renderer exposes
// the PreRender contract and round-trips through the buffer.
func TestRenderResultAllRepresentations(t *testing.T) {
	t.Run("indented json", func(t *testing.T) {
		buf := render.AcquireBuffer()
		defer render.ReleaseBuffer(buf)
		r := render.IndentedJSON{Data: H{"a": 1}}
		w := httptest.NewRecorder()
		require.NoError(t, r.PreRender(w, buf))
		assert.Equal(t, "application/json; charset=utf-8", w.Header().Get("Content-Type"))
		assert.Contains(t, buf.String(), "\n    ")
	})

	t.Run("secure json", func(t *testing.T) {
		buf := render.AcquireBuffer()
		defer render.ReleaseBuffer(buf)
		r := render.SecureJSON{Prefix: "while(1);", Data: []int{1, 2}}
		w := httptest.NewRecorder()
		require.NoError(t, r.PreRender(w, buf))
		assert.True(t, strings.HasPrefix(buf.String(), "while(1);"))
	})

	t.Run("jsonp", func(t *testing.T) {
		buf := render.AcquireBuffer()
		defer render.ReleaseBuffer(buf)
		r := render.JsonpJSON{Callback: "cb", Data: H{"a": 1}}
		w := httptest.NewRecorder()
		require.NoError(t, r.PreRender(w, buf))
		assert.True(t, strings.HasPrefix(buf.String(), "cb("))
	})

	t.Run("ascii json", func(t *testing.T) {
		buf := render.AcquireBuffer()
		defer render.ReleaseBuffer(buf)
		r := render.AsciiJSON{Data: H{"lang": "go语言"}}
		w := httptest.NewRecorder()
		require.NoError(t, r.PreRender(w, buf))
		assert.NotContains(t, buf.String(), "语")
	})

	t.Run("data", func(t *testing.T) {
		buf := render.AcquireBuffer()
		defer render.ReleaseBuffer(buf)
		r := render.Data{ContentType: "application/octet-stream", Data: []byte("bin")}
		w := httptest.NewRecorder()
		require.NoError(t, r.PreRender(w, buf))
		assert.Equal(t, "3", w.Header().Get("Content-Length"))
		assert.Equal(t, "bin", buf.String())
	})

	t.Run("pdf", func(t *testing.T) {
		buf := render.AcquireBuffer()
		defer render.ReleaseBuffer(buf)
		r := render.PDF{Data: []byte("%PDF-1.4")}
		w := httptest.NewRecorder()
		require.NoError(t, r.PreRender(w, buf))
		assert.Equal(t, "application/pdf", w.Header().Get("Content-Type"))
		assert.Equal(t, "%PDF-1.4", buf.String())
	})

	t.Run("yaml", func(t *testing.T) {
		buf := render.AcquireBuffer()
		defer render.ReleaseBuffer(buf)
		r := render.YAML{Data: H{"foo": "bar"}}
		w := httptest.NewRecorder()
		require.NoError(t, r.PreRender(w, buf))
		assert.Equal(t, "foo: bar\n", buf.String())
	})

	t.Run("toml", func(t *testing.T) {
		buf := render.AcquireBuffer()
		defer render.ReleaseBuffer(buf)
		r := render.TOML{Data: H{"foo": "bar"}}
		w := httptest.NewRecorder()
		require.NoError(t, r.PreRender(w, buf))
		assert.Equal(t, "foo = 'bar'\n", buf.String())
	})

	t.Run("bson", func(t *testing.T) {
		buf := render.AcquireBuffer()
		defer render.ReleaseBuffer(buf)
		r := render.BSON{Data: H{"foo": "bar"}}
		w := httptest.NewRecorder()
		require.NoError(t, r.PreRender(w, buf))
		assert.NotEmpty(t, buf.Bytes())
	})

	t.Run("html", func(t *testing.T) {
		buf := render.AcquireBuffer()
		defer render.ReleaseBuffer(buf)
		tmpl := template.Must(template.New("t").Parse(`Hello {{.name}}`))
		r := render.HTML{Template: tmpl, Name: "t", Data: H{"name": "gin"}}
		w := httptest.NewRecorder()
		require.NoError(t, r.PreRender(w, buf))
		assert.Equal(t, "Hello gin", buf.String())
	})

	t.Run("string", func(t *testing.T) {
		buf := render.AcquireBuffer()
		defer render.ReleaseBuffer(buf)
		r := render.String{Format: "x=%d", Data: []any{7}}
		w := httptest.NewRecorder()
		require.NoError(t, r.PreRender(w, buf))
		assert.Equal(t, "x=7", buf.String())
	})

	t.Run("xml", func(t *testing.T) {
		buf := render.AcquireBuffer()
		defer render.ReleaseBuffer(buf)
		r := render.XML{Data: H{"foo": "bar"}}
		w := httptest.NewRecorder()
		require.NoError(t, r.PreRender(w, buf))
		assert.Equal(t, "<map><foo>bar</foo></map>", buf.String())
	})
}

// TestRenderResultNoBufferAccumulationAcrossRequests exercises the pooled
// context lifecycle: many sequential requests must not grow per-context
// buffer state.
func TestRenderResultNoBufferAccumulationAcrossRequests(t *testing.T) {
	router := New()
	router.GET("/", func(c *Context) {
		result := c.NegotiateResult(http.StatusOK, Negotiate{
			Offered: []string{MIMEJSON},
			Data:    H{"i": 1},
		})
		assert.Equal(t, RenderSuccess, result.Outcome)
		result.Release()
	})

	for range 100 {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		router.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.JSONEq(t, `{"i":1}`, w.Body.String())
	}
}

// TestRenderResultRealServerEndToEnd drives the full path through a real
// http.Server (not just a ResponseRecorder) to observe wire-level semantics:
// accurate Content-Length, HEAD body stripping and the safe error response.
func TestRenderResultRealServerEndToEnd(t *testing.T) {
	router := New()
	router.GET("/json", func(c *Context) {
		c.JSON(http.StatusOK, H{"foo": "bar"})
	})
	router.HEAD("/json", func(c *Context) {
		c.JSON(http.StatusOK, H{"foo": "bar"})
	})
	router.GET("/broken", func(c *Context) {
		result := c.RenderResult(http.StatusOK, render.JSON{Data: make(chan int)})
		result.Release()
	})

	srv := httptest.NewServer(router)
	defer srv.Close()

	t.Run("get sets content length and full body", func(t *testing.T) {
		resp, err := http.Get(srv.URL + "/json")
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "application/json; charset=utf-8", resp.Header.Get("Content-Type"))
		assert.Equal(t, "13", resp.Header.Get("Content-Length"))
		assert.JSONEq(t, `{"foo":"bar"}`, string(body))
	})

	t.Run("head strips body but keeps headers", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodHead, srv.URL+"/json", nil)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "application/json; charset=utf-8", resp.Header.Get("Content-Type"))
		assert.Empty(t, body, "the http.Server must strip the HEAD response body")
	})

	t.Run("encoding failure yields single safe error", func(t *testing.T) {
		resp, err := http.Get(srv.URL + "/broken")
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)

		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		assert.Equal(t, "text/plain; charset=utf-8", resp.Header.Get("Content-Type"))
		assert.Equal(t, "Internal Server Error\n", string(body))
	})
}

// Ensure unused imports are referenced if helper set changes.
var (
	_           = bytes.MinRead
	_ io.Reader = (*failingReader)(nil)
)
