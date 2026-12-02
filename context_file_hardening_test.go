// Copyright 2026 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeDeterministicFile creates a file of the given size with a repeatable
// byte pattern and returns its contents for exact range comparisons.
func writeDeterministicFile(t *testing.T, path string, size int) []byte {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*7 + i/257)
	}
	require.NoError(t, os.WriteFile(path, data, 0o644))
	return data
}

func newFileTestContext(t *testing.T, method, target string, headers map[string]string) (*Context, *httptest.ResponseRecorder) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := CreateTestContext(rec)
	req := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	c.Request = req
	return c, rec
}

// TestContextFileRangeRequests verifies Context.File keeps serving exact byte
// ranges through the commit-tracking writer (single, open-ended and suffix
// ranges, plus 416 for unsatisfiable ranges).
func TestContextFileRangeRequests(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.bin")
	const size = 200000
	data := writeDeterministicFile(t, path, size)

	t.Run("single range", func(t *testing.T) {
		c, rec := newFileTestContext(t, http.MethodGet, "/sample.bin", map[string]string{
			"Range": "bytes=1000-1999",
		})
		c.File(path)

		assert.Equal(t, http.StatusPartialContent, rec.Code)
		assert.Equal(t, "bytes", rec.Header().Get("Accept-Ranges"))
		assert.Equal(t, fmt.Sprintf("bytes 1000-1999/%d", size), rec.Header().Get("Content-Range"))
		assert.Equal(t, "1000", rec.Header().Get("Content-Length"))
		assert.Equal(t, data[1000:2000], rec.Body.Bytes())
		assert.True(t, c.Writer.Committed())
		require.NoError(t, c.Writer.WriteError())
	})

	t.Run("open ended range", func(t *testing.T) {
		c, rec := newFileTestContext(t, http.MethodGet, "/sample.bin", map[string]string{
			"Range": "bytes=100000-",
		})
		c.File(path)

		assert.Equal(t, http.StatusPartialContent, rec.Code)
		assert.Equal(t, fmt.Sprintf("bytes 100000-%d/%d", size-1, size), rec.Header().Get("Content-Range"))
		assert.Equal(t, data[100000:], rec.Body.Bytes())
	})

	t.Run("suffix range", func(t *testing.T) {
		c, rec := newFileTestContext(t, http.MethodGet, "/sample.bin", map[string]string{
			"Range": "bytes=-1234",
		})
		c.File(path)

		start := size - 1234
		assert.Equal(t, http.StatusPartialContent, rec.Code)
		assert.Equal(t, fmt.Sprintf("bytes %d-%d/%d", start, size-1, size), rec.Header().Get("Content-Range"))
		assert.Equal(t, data[start:], rec.Body.Bytes())
	})

	t.Run("unsatisfiable range", func(t *testing.T) {
		c, rec := newFileTestContext(t, http.MethodGet, "/sample.bin", map[string]string{
			"Range": "bytes=999999-",
		})
		c.File(path)

		assert.Equal(t, http.StatusRequestedRangeNotSatisfiable, rec.Code)
		assert.Equal(t, fmt.Sprintf("bytes */%d", size), rec.Header().Get("Content-Range"))
		require.NoError(t, c.Writer.WriteError(), "the 416 error response itself writes fine to a healthy recorder")
	})

	t.Run("plain full GET and HEAD stay compatible", func(t *testing.T) {
		c, rec := newFileTestContext(t, http.MethodGet, "/sample.bin", nil)
		c.File(path)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, strconv.Itoa(size), rec.Header().Get("Content-Length"))
		assert.Equal(t, data, rec.Body.Bytes())

		h, hrec := newFileTestContext(t, http.MethodHead, "/sample.bin", nil)
		h.File(path)
		h.Writer.WriteHeaderNow() // HEAD has no body; flush the stored 200 like the engine would
		assert.Equal(t, http.StatusOK, hrec.Code)
		assert.Empty(t, hrec.Body.Bytes(), "HEAD must not carry a body")
		assert.Equal(t, strconv.Itoa(size), hrec.Header().Get("Content-Length"))
	})
}

// TestContextFileConditionalHeaders verifies If-Modified-Since and
// If-None-Match preconditions are honored (304 with no body).
func TestContextFileConditionalHeaders(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.txt")
	data := writeDeterministicFile(t, path, 128)
	st, err := os.Stat(path)
	require.NoError(t, err)
	lastModified := st.ModTime().UTC().Truncate(time.Second).Format(http.TimeFormat)

	t.Run("If-Modified-Since equal Last-Modified returns 304", func(t *testing.T) {
		c, rec := newFileTestContext(t, http.MethodGet, "/sample.txt", map[string]string{
			"If-Modified-Since": lastModified,
		})
		c.File(path)
		// A 304 has no body, so the engine's post-handler WriteHeaderNow is
		// what flushes the stored status; emulate that lifecycle step here.
		c.Writer.WriteHeaderNow()
		assert.Equal(t, http.StatusNotModified, rec.Code)
		assert.Empty(t, rec.Body.Bytes())
		assert.Equal(t, lastModified, rec.Header().Get("Last-Modified"))
	})

	t.Run("If-Modified-Since in the past returns 200", func(t *testing.T) {
		old := st.ModTime().Add(-2 * time.Hour).UTC().Format(http.TimeFormat)
		c, rec := newFileTestContext(t, http.MethodGet, "/sample.txt", map[string]string{
			"If-Modified-Since": old,
		})
		c.File(path)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, data, rec.Body.Bytes())
	})

	t.Run("If-None-Match matching ETag returns 304", func(t *testing.T) {
		c, rec := newFileTestContext(t, http.MethodGet, "/sample.txt", map[string]string{
			"If-None-Match": `"gin-test-etag"`,
		})
		c.Writer.Header().Set("ETag", `"gin-test-etag"`)
		c.File(path)
		c.Writer.WriteHeaderNow() // flush the body-less 304 status
		assert.Equal(t, http.StatusNotModified, rec.Code)
		assert.Empty(t, rec.Body.Bytes())
	})

	t.Run("If-None-Match mismatching ETag returns 200", func(t *testing.T) {
		c, rec := newFileTestContext(t, http.MethodGet, "/sample.txt", map[string]string{
			"If-None-Match": `"other-etag"`,
		})
		c.Writer.Header().Set("ETag", `"gin-test-etag"`)
		c.File(path)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.NotEmpty(t, rec.Body.Bytes())
	})
}

// TestContextFileAttachmentKeepsRange verifies the download disposition header
// and Range handling coexist.
func TestContextFileAttachmentKeepsRange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.bin")
	const size = 5000
	data := writeDeterministicFile(t, path, size)

	c, rec := newFileTestContext(t, http.MethodGet, "/download", map[string]string{
		"Range": "bytes=100-199",
	})
	c.FileAttachment(path, "report.bin")

	assert.Equal(t, http.StatusPartialContent, rec.Code)
	assert.Contains(t, rec.Header().Get("Content-Disposition"), `attachment; filename="report.bin"`)
	assert.Equal(t, fmt.Sprintf("bytes 100-199/%d", size), rec.Header().Get("Content-Range"))
	assert.Equal(t, data[100:200], rec.Body.Bytes())
}

// fileDisconnectObs records the writer state observed by the handler after a
// file transfer, synchronized for the test goroutine.
type fileDisconnectObs struct {
	mu        sync.Mutex
	committed bool
	writeErr  error
	done      chan struct{}
	once      sync.Once
}

func newFileDisconnectObs() *fileDisconnectObs {
	return &fileDisconnectObs{done: make(chan struct{})}
}

func (o *fileDisconnectObs) record(w ResponseWriter) {
	o.mu.Lock()
	o.committed = w.Committed()
	o.writeErr = w.WriteError()
	o.mu.Unlock()
	o.once.Do(func() { close(o.done) })
}

// TestContextFileOverRealServerRangeAndConditional exercises the full HTTP
// stack (real TCP listener + net/http server + gin writer) for Range and
// conditional requests, including the attachment disposition header.
func TestContextFileOverRealServerRangeAndConditional(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "large.bin")
	const size = 32 << 20 // 32 MiB
	data := writeDeterministicFile(t, path, size)

	r := New()
	r.GET("/file", func(c *Context) {
		c.File(path)
	})
	r.GET("/attachment", func(c *Context) {
		c.FileAttachment(path, "large.bin")
	})
	ts := httptest.NewServer(r)
	defer ts.Close()

	// Exact range over a real connection.
	rangeReq, err := http.NewRequest(http.MethodGet, ts.URL+"/file", nil)
	require.NoError(t, err)
	rangeReq.Header.Set("Range", "bytes=1024-2047")
	resp, err := http.DefaultClient.Do(rangeReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusPartialContent, resp.StatusCode)
	rangeBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	resp.Body.Close()
	require.Len(t, rangeBody, 1024)
	assert.Equal(t, data[1024:2048], rangeBody)
	assert.Equal(t, fmt.Sprintf("bytes 1024-2047/%d", size), resp.Header.Get("Content-Range"))
	assert.Equal(t, "bytes", resp.Header.Get("Accept-Ranges"))

	// Conditional request over a real connection: reuse the Last-Modified.
	fullReq, err := http.NewRequest(http.MethodGet, ts.URL+"/file", nil)
	require.NoError(t, err)
	fullResp, err := http.DefaultClient.Do(fullReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, fullResp.StatusCode)
	lastModified := fullResp.Header.Get("Last-Modified")
	require.NotEmpty(t, lastModified)
	fullBody, err := io.ReadAll(fullResp.Body)
	require.NoError(t, err)
	fullResp.Body.Close()
	assert.Len(t, fullBody, size)

	condReq, err := http.NewRequest(http.MethodGet, ts.URL+"/file", nil)
	require.NoError(t, err)
	condReq.Header.Set("If-Modified-Since", lastModified)
	condResp, err := http.DefaultClient.Do(condReq)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, condResp.Body)
	condResp.Body.Close()
	assert.Equal(t, http.StatusNotModified, condResp.StatusCode)

	// Attachment + range over a real connection.
	attReq, err := http.NewRequest(http.MethodGet, ts.URL+"/attachment", nil)
	require.NoError(t, err)
	attReq.Header.Set("Range", "bytes=0-99")
	attResp, err := http.DefaultClient.Do(attReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusPartialContent, attResp.StatusCode)
	attBody, err := io.ReadAll(attResp.Body)
	require.NoError(t, err)
	attResp.Body.Close()
	assert.Len(t, attBody, 100)
	assert.Contains(t, attResp.Header.Get("Content-Disposition"), `attachment; filename="large.bin"`)
}

// TestContextFileClientDisconnectRecordsFailure opens a raw connection, reads
// only the response headers (proving the response was committed with 200),
// then resets the connection while a large file is still streaming. The
// handler must observe the latched writer failure via Committed/WriteError,
// which is the observable state the Logger/error pipeline can act on.
func TestContextFileClientDisconnectRecordsFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.bin")
	const size = 32 << 20 // 32 MiB: far larger than socket buffers, so the RST is noticed mid-copy
	writeDeterministicFile(t, path, size)

	obs := newFileDisconnectObs()
	r := New()
	r.GET("/disconnect", func(c *Context) {
		c.File(path)
		obs.record(c.Writer)
	})
	ts := httptest.NewServer(r)
	defer ts.Close()

	base, err := url.Parse(ts.URL)
	require.NoError(t, err)

	conn, err := net.Dial("tcp", base.Host)
	require.NoError(t, err)
	defer conn.Close()

	_, err = fmt.Fprintf(conn, "GET /disconnect HTTP/1.1\r\nHost: %s\r\n\r\n", base.Host)
	require.NoError(t, err)

	br := bufio.NewReader(conn)
	var statusLine string
	for {
		line, readErr := br.ReadString('\n')
		require.NoError(t, readErr)
		if statusLine == "" {
			statusLine = line
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	assert.Contains(t, statusLine, "200")
	// Pull a little body so the server is definitely mid-copy.
	_, _ = br.Read(make([]byte, 4096))

	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetLinger(0) // send RST on close instead of a graceful FIN
	}
	require.NoError(t, conn.Close())

	select {
	case <-obs.done:
	case <-time.After(15 * time.Second):
		t.Fatal("file handler did not observe the client disconnect in time")
	}

	obs.mu.Lock()
	defer obs.mu.Unlock()
	assert.True(t, obs.committed, "the large file response must have been committed before the failure")
	require.Error(t, obs.writeErr, "the writer must latch the disconnect/copy failure for observability")
}
