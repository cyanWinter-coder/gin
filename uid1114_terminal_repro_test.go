// Copyright 2026 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// uid1114SafeBuffer is a mutex-protected output buffer for tests that drive a
// real server: middleware logs from server goroutines while the test polls.
type uid1114SafeBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *uid1114SafeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *uid1114SafeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// errUID1114BrokenWrite stands in for a broken pipe / connection reset during
// response writing.
var errUID1114BrokenWrite = errors.New("uid1114: simulated broken connection")

// uid1114FailWriter wraps httptest.ResponseRecorder and fails every Write after
// limit accepted bytes. A write crossing the limit returns the accepted
// prefix together with the failure, mirroring a partial write followed by a
// dead connection.
type uid1114FailWriter struct {
	*httptest.ResponseRecorder
	limit    int
	accepted int
	calls    atomic.Int32
}

func newUID1114FailWriter(limit int) *uid1114FailWriter {
	return &uid1114FailWriter{
		ResponseRecorder: httptest.NewRecorder(),
		limit:            limit,
	}
}

func (w *uid1114FailWriter) Write(p []byte) (int, error) {
	w.calls.Add(1)
	if w.accepted >= w.limit {
		return 0, errUID1114BrokenWrite
	}
	room := w.limit - w.accepted
	if len(p) > room {
		p = p[:room]
	}
	n, _ := w.ResponseRecorder.Write(p)
	w.accepted += n
	if w.accepted >= w.limit {
		return n, errUID1114BrokenWrite
	}
	return n, nil
}

// uid1114CountGINLines counts the access-log lines emitted by the Logger
// middleware in buf.
func uid1114CountGINLines(t *testing.T, buf *strings.Builder) int {
	t.Helper()
	return strings.Count(buf.String(), "[GIN] ")
}

// TestUID1114ReproPanicAfterCommitIsFinalizedOnce reproduces the core
// "middleware/handler already answered 2xx, then the handler panics" path with
// a recovery handler that renders an error JSON (a common CustomRecovery
// pattern). Before the fix the error payload was appended to the committed
// body and the terminal state was recorded by several paths; afterwards the
// committed status/body are untouched, each diagnostic is emitted once, and
// the engine keeps serving.
func TestUID1114ReproPanicAfterCommitIsFinalizedOnce(t *testing.T) {
	var access, recovery strings.Builder

	r := gin.New()
	r.Use(gin.LoggerWithWriter(&access))
	r.Use(gin.CustomRecoveryWithWriter(&recovery, func(c *gin.Context, rec any) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprint(rec)})
	}))
	r.GET("/committed-panic", func(c *gin.Context) {
		c.String(http.StatusOK, "committed-body-")
		panic("uid1114-boom-after-commit")
	})
	r.GET("/healthy", func(c *gin.Context) {
		c.String(http.StatusOK, "healthy-response")
	})

	// The original reproduction path.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/committed-panic", nil))

	assert.Equal(t, http.StatusOK, w.Code, "the committed 2xx status must be the unique terminal status")
	assert.Equal(t, "committed-body-", w.Body.String(), "the recoverer must not append an error body after commit")
	assert.NotContains(t, w.Body.String(), "uid1114-boom-after-commit")
	assert.NotContains(t, w.Body.String(), `"error"`)

	assert.Equal(t, 1, uid1114CountGINLines(t, &access), "exactly one access log line")
	assert.Equal(t, 1, strings.Count(recovery.String(), "panic recovered"), "exactly one recovery diagnostic")
	assert.Contains(t, recovery.String(), "uid1114-boom-after-commit")

	// A second failure on the same pooled engine must not accumulate state.
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/committed-panic", nil))
	assert.Equal(t, http.StatusOK, w2.Code)
	assert.Equal(t, "committed-body-", w2.Body.String())
	assert.Equal(t, 2, uid1114CountGINLines(t, &access), "one access line per request")
	assert.Equal(t, 2, strings.Count(recovery.String(), "panic recovered"), "one recovery diagnostic per request")

	// The engine continues to serve unrelated requests.
	w3 := httptest.NewRecorder()
	r.ServeHTTP(w3, httptest.NewRequest(http.MethodGet, "/healthy", nil))
	assert.Equal(t, http.StatusOK, w3.Code)
	assert.Equal(t, "healthy-response", w3.Body.String())
	assert.Equal(t, 3, uid1114CountGINLines(t, &access))
}

// TestUID1114ReproWriteFailureStopsLateErrorWrites reproduces the network
// write-failure path: the body write fails mid-transfer, and the handler (or a
// downstream error handler) tries to render a 500 afterwards. The writer must
// latch the first failure and suppress all later writes so no error payload
// is appended and the underlying connection is not touched again.
func TestUID1114ReproWriteFailureStopsLateErrorWrites(t *testing.T) {
	var access, recovery strings.Builder

	r := gin.New()
	r.Use(gin.LoggerWithWriter(&access))
	r.Use(gin.RecoveryWithWriter(&recovery))
	r.GET("/download", func(c *gin.Context) {
		// First write crosses the 4-byte limit: the underlying accepts "0123"
		// and reports the simulated connection failure.
		c.String(http.StatusOK, "0123456789ABCDEF")
		// Conventional late error handling after observing the failed write.
		c.JSON(http.StatusInternalServerError, gin.H{"error": "late-boom"})
	})

	fw := newUID1114FailWriter(4)
	r.ServeHTTP(fw, httptest.NewRequest(http.MethodGet, "/download", nil))

	assert.Equal(t, http.StatusOK, fw.Code, "the committed status stays 200")
	assert.Equal(t, "0123", fw.Body.String(), "only the accepted prefix is retained")
	assert.NotContains(t, fw.Body.String(), "late-boom")
	assert.Equal(t, int32(1), fw.calls.Load(), "suppressed late writes must not reach the underlying writer")
	assert.Empty(t, recovery.String(), "no panic is involved in a plain write failure")
	assert.Equal(t, 1, uid1114CountGINLines(t, &access), "exactly one access log line")

	// The engine keeps processing requests after the broken write.
	ok := httptest.NewRecorder()
	r.GET("/ok", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	r.ServeHTTP(ok, httptest.NewRequest(http.MethodGet, "/ok", nil))
	assert.Equal(t, http.StatusOK, ok.Code)
	assert.Equal(t, "ok", ok.Body.String())
}

// TestUID1114ReproClientCancellationIsNotServerPanic verifies that a panic
// carrying a client-cancellation / connection-loss cause is classified as a
// client-side diagnostic instead of a server panic: no "[Recovery] panic
// recovered" stack trace and no synthetic 500 handling.
func TestUID1114ReproClientCancellationIsNotServerPanic(t *testing.T) {
	cases := []struct {
		name string
		rec  any
		want string
	}{
		{
			name: "wrapped context.Canceled",
			rec:  fmt.Errorf("handler aborted: %w", context.Canceled),
			want: "context canceled",
		},
		{
			name: "context.DeadlineExceeded",
			rec:  context.DeadlineExceeded,
			want: "context deadline exceeded",
		},
		{
			name: "closed connection",
			rec:  fmt.Errorf("write: %w", net.ErrClosed),
			want: "use of closed network connection",
		},
		{
			name: "broken pipe op error",
			rec:  &net.OpError{Op: "write", Err: &os.SyscallError{Err: syscall.EPIPE}},
			want: "broken pipe",
		},
		{
			name: "http abort sentinel",
			rec:  http.ErrAbortHandler,
			want: "net/http: abort Handler",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var recovery strings.Builder
			r := gin.New()
			r.Use(gin.RecoveryWithWriter(&recovery))
			r.GET("/cancel", func(c *gin.Context) {
				panic(tc.rec)
			})
			r.GET("/ok", func(c *gin.Context) {
				c.String(http.StatusOK, "still-serving")
			})

			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/cancel", nil))

			log := recovery.String()
			assert.NotContains(t, log, "panic recovered", "client cancellation must not be logged as a server panic")
			assert.NotContains(t, log, "goroutine ", "no panic stack trace for client-side failure")
			assert.Contains(t, strings.ToLower(log), strings.ToLower(tc.want), "diagnostic should record the client-side cause")
			// The diagnostic-only path preserves the default commit and does
			// not run the 500 error handler.
			assert.NotEqual(t, http.StatusInternalServerError, w.Code)

			// Subsequent requests are unaffected.
			ok := httptest.NewRecorder()
			r.ServeHTTP(ok, httptest.NewRequest(http.MethodGet, "/ok", nil))
			assert.Equal(t, http.StatusOK, ok.Code)
			assert.Equal(t, "still-serving", ok.Body.String())
		})
	}
}

// TestUID1114ReproRealClientCancelKeepsServerHealthy drives a real
// httptest.Server with a client that cancels mid-request. The server-side
// handler observes request-context cancellation and returns normally; no
// recovery diagnostic must be produced, exactly one access line is logged for
// the cancelled request, and a follow-up request succeeds.
func TestUID1114ReproRealClientCancelKeepsServerHealthy(t *testing.T) {
	var access, recovery uid1114SafeBuffer

	r := gin.New()
	r.Use(gin.LoggerWithWriter(&access))
	r.Use(gin.RecoveryWithWriter(&recovery))

	entered := make(chan struct{})
	release := make(chan struct{})
	r.GET("/slow", func(c *gin.Context) {
		close(entered)
		select {
		case <-c.Request.Context().Done():
			// Client went away; return cleanly.
			return
		case <-release:
			return
		}
	})
	r.GET("/ok", func(c *gin.Context) {
		c.String(http.StatusOK, "alive")
	})

	srv := httptest.NewServer(r)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/slow", nil)
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("handler was never entered")
	}
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled request did not finish")
	}
	close(release)

	// Give the server-side Logger a moment? Logger runs synchronously within
	// ServeHTTP before the handler goroutine... the request is served in the
	// server's own goroutine; wait for the access line to appear.
	require.Eventually(t, func() bool {
		return strings.Contains(access.String(), "/slow")
	}, 2*time.Second, 10*time.Millisecond)

	assert.Empty(t, recovery.String(), "a clean client cancellation must not trigger recovery")
	assert.Equal(t, 1, strings.Count(access.String(), "/slow"), "exactly one access line for the cancelled request")

	// The server still serves subsequent requests.
	resp, err := http.Get(srv.URL + "/ok")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "alive", string(body))
}

// TestUID1114ReproShortCircuitStatusLocked tests the middleware early-return
// path: an inner auth middleware selects 401 and aborts; an outer middleware
// resuming after c.Next() must not be able to override the terminal status.
// Middleware order and the post-Next side effects are preserved.
func TestUID1114ReproShortCircuitStatusLocked(t *testing.T) {
	signature := ""

	r := gin.New()
	r.Use(func(c *gin.Context) {
		signature += "A"
		c.Next()
		// Must not override the aborted 401 once it is the terminal state.
		c.Status(http.StatusOK)
		signature += "B"
	})
	r.Use(func(c *gin.Context) {
		signature += "C"
		c.Status(http.StatusUnauthorized)
		c.Abort()
		// Repeated terminal operations are idempotent.
		c.Abort()
		c.Status(http.StatusInternalServerError)
		signature += "D"
	})
	r.Use(func(c *gin.Context) {
		signature += " X "
	})
	r.GET("/", func(c *gin.Context) {
		signature += " Y "
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Equal(t, "ACDB", signature, "middleware order and post-Next execution must be unchanged")
	assert.Empty(t, w.Body.String())
}

// TestUID1114ReproPoolReuseAfterFailures verifies that repeated panicking
// requests and cancellations do not leak request-scoped keys/errors into the
// next request served by the pooled Context.
func TestUID1114ReproPoolReuseAfterFailures(t *testing.T) {
	var recovery strings.Builder
	r := gin.New()
	r.Use(gin.RecoveryWithWriter(&recovery))
	r.Use(func(c *gin.Context) {
		if u := c.GetHeader("X-User"); u != "" {
			c.Set("uid1114-user", u)
		}
		c.Next()
	})
	r.GET("/fail", func(c *gin.Context) {
		panic("uid1114 repeated failure")
	})
	r.GET("/who", func(c *gin.Context) {
		user, exists := c.Get("uid1114-user")
		if !exists {
			user = "anonymous"
		}
		c.String(http.StatusOK, "%v", user)
	})

	for i := 0; i < 10; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/fail", nil))
		assert.Equal(t, http.StatusInternalServerError, w.Code, "panic route returns unified 500 while uncommitted")
	}
	assert.Equal(t, 10, strings.Count(recovery.String(), "panic recovered"))

	// Authenticated request after the failures sees its own value.
	wAuth := httptest.NewRecorder()
	reqAuth := httptest.NewRequest(http.MethodGet, "/who", nil)
	reqAuth.Header.Set("X-User", "alice")
	r.ServeHTTP(wAuth, reqAuth)
	assert.Equal(t, http.StatusOK, wAuth.Code)
	assert.Equal(t, "alice", wAuth.Body.String())

	// An unauthenticated reuse must not see alice from the previous request.
	wAnon := httptest.NewRecorder()
	r.ServeHTTP(wAnon, httptest.NewRequest(http.MethodGet, "/who", nil))
	assert.Equal(t, http.StatusOK, wAnon.Code)
	assert.Equal(t, "anonymous", wAnon.Body.String())
}
