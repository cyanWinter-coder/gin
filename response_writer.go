// Copyright 2014 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
)

const (
	noWritten     = -1
	defaultStatus = http.StatusOK
)

var errHijackAlreadyWritten = errors.New("gin: response body already written")

// ResponseWriter ...
type ResponseWriter interface {
	http.ResponseWriter
	http.Hijacker
	http.Flusher
	http.CloseNotifier

	// Status returns the HTTP response status code of the current request.
	Status() int

	// Size returns the number of bytes already written into the response http body.
	// See Written()
	Size() int

	// WriteString writes the string into the response body.
	WriteString(string) (int, error)

	// Written returns true if the response body was already written.
	Written() bool

	// Committed reports whether the response status line and headers have been
	// committed to the underlying connection (or the connection has been
	// hijacked). Once committed the status code and headers can no longer be
	// changed, and a later failure cannot be turned into a different response.
	Committed() bool

	// WriteError returns the first error encountered while writing the response
	// (a failed copy, a client disconnect, ...), or nil if no write has failed.
	// When a non-nil error is returned the writer is in a failed state and any
	// further Write/WriteString calls are discarded instead of appending more
	// bytes to the already committed response.
	WriteError() error

	// WriteHeaderNow forces to write the http header (status code + headers).
	WriteHeaderNow()

	// Pusher get the http.Pusher for server push
	Pusher() http.Pusher
}

type responseWriter struct {
	http.ResponseWriter
	size   int
	status int

	// committed is set as soon as the status line/headers are handed to the
	// underlying ResponseWriter (see WriteHeaderNow) or the connection is
	// hijacked. It is the explicit, reset-safe counterpart of the size-based
	// Written() predicate.
	committed bool

	// writeErr latches the first error reported by the underlying writer or by
	// a renderer that failed after the response was committed. Once set,
	// subsequent writes are stopped so error payloads cannot be appended to a
	// truncated/already-sent response.
	writeErr error
}

var _ ResponseWriter = (*responseWriter)(nil)

func (w *responseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *responseWriter) reset(writer http.ResponseWriter) {
	w.ResponseWriter = writer
	w.size = noWritten
	w.status = defaultStatus
	w.committed = false
	w.writeErr = nil
}

func (w *responseWriter) WriteHeader(code int) {
	if code > 0 && w.status != code {
		if w.Written() {
			debugPrint("[WARNING] Headers were already written. Wanted to override status code %d with %d", w.status, code)
			return
		}
		w.status = code
	}
}

func (w *responseWriter) WriteHeaderNow() {
	// Keep the historical size-based guard (size == noWritten means the header
	// has not been flushed yet) so zero-value responseWriter literals and the
	// existing Written()/Size() contract keep working.
	if !w.Written() {
		w.size = 0
		w.committed = true
		w.ResponseWriter.WriteHeader(w.status)
	}
}

func (w *responseWriter) Write(data []byte) (n int, err error) {
	w.WriteHeaderNow()
	if w.writeErr != nil {
		// The response is already broken; never forward more bytes. Returning
		// the latched error lets io.Copy/renderers/Stream stop promptly.
		return 0, w.writeErr
	}
	n, err = w.ResponseWriter.Write(data)
	w.size += n
	if err != nil {
		w.writeErr = err
	}
	return
}

func (w *responseWriter) WriteString(s string) (n int, err error) {
	w.WriteHeaderNow()
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	n, err = io.WriteString(w.ResponseWriter, s)
	w.size += n
	if err != nil {
		w.writeErr = err
	}
	return
}

// markFailed latches err as the response failure when the failure originated
// outside the writer itself (for example a streaming reader returned an error
// mid-copy after some bytes were already sent). The first failure is kept.
func (w *responseWriter) markFailed(err error) {
	if err == nil || w.writeErr != nil {
		return
	}
	w.writeErr = err
}

func (w *responseWriter) Status() int {
	return w.status
}

func (w *responseWriter) Size() int {
	return w.size
}

func (w *responseWriter) Written() bool {
	return w.size != noWritten
}

func (w *responseWriter) Committed() bool {
	return w.committed
}

func (w *responseWriter) WriteError() error {
	return w.writeErr
}

// Hijack implements the http.Hijacker interface.
func (w *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	// Allow hijacking before any data is written (size == -1) or after headers are written (size == 0),
	// but not after body data is written (size > 0). For compatibility with websocket libraries (e.g., github.com/coder/websocket)
	if w.size > 0 {
		return nil, nil, errHijackAlreadyWritten
	}
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	if w.size < 0 {
		w.size = 0
	}
	conn, readWriter, err := hijacker.Hijack()
	if err == nil {
		w.committed = true
	}
	return conn, readWriter, err
}

// CloseNotify implements the http.CloseNotifier interface.
func (w *responseWriter) CloseNotify() <-chan bool {
	if cn, ok := w.ResponseWriter.(http.CloseNotifier); ok {
		return cn.CloseNotify()
	}
	return nil
}

// Flush implements the http.Flusher interface.
func (w *responseWriter) Flush() {
	w.WriteHeaderNow()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *responseWriter) Pusher() (pusher http.Pusher) {
	if pusher, ok := w.ResponseWriter.(http.Pusher); ok {
		return pusher
	}
	return nil
}
