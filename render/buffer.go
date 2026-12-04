// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package render

import (
	"bytes"
	"net/http"
	"sync"
)

// PreRender is implemented by renderers whose representation can be fully
// produced before the response is committed. The implementation must only
// write into the provided http.ResponseWriter's header map (via
// WriteContentType) and the buffer, never triggering an actual status code
// or body write on the underlying connection.
//
// Renderers that cannot buffer their output (large streams, Server-Sent
// Events) should implement StreamRender instead.
type PreRender interface {
	Render

	// PreRender writes the Content-Type into w's header map and encodes the
	// full representation into buf. Returning a non-nil error guarantees that
	// nothing has been committed to the client, so the caller is still free to
	// select a different, safe error representation.
	PreRender(w http.ResponseWriter, buf *bytes.Buffer) error
}

// StreamRender marks renderers that write their representation directly to
// the connection and therefore cannot be pre-encoded. Once a StreamRender
// starts, the response is committed: a mid-stream failure must not be
// rewritten, only reported.
type StreamRender interface {
	Render

	// StreamRender is a marker method. It carries no behavior beyond
	// identifying streaming renderers to the commit machinery.
	StreamRender()
}

// bufferPool reuses encoding buffers across requests. Buffers are always
// returned through ReleaseBuffer, so repeated requests do not accumulate
// allocations.
var bufferPool = sync.Pool{
	New: func() any {
		return new(bytes.Buffer)
	},
}

// maxPooledBuffer bounds the capacity of buffers retained by the pool; larger
// buffers are dropped on release so one oversized response cannot
// permanently inflate memory.
const maxPooledBuffer = 32 << 10 // 32 KiB

// AcquireBuffer returns a reset buffer from the shared pool.
func AcquireBuffer() *bytes.Buffer {
	buf := bufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

// ReleaseBuffer returns a buffer to the shared pool. The reference must not
// be used afterwards. Very large buffers are dropped instead of being pooled
// so a single oversized response cannot permanently inflate memory.
func ReleaseBuffer(buf *bytes.Buffer) {
	if buf == nil {
		return
	}
	if buf.Cap() > maxPooledBuffer {
		return
	}
	bufferPool.Put(buf)
}
