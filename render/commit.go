// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package render

import (
	"bytes"
	"net/http"
)

// Commit writes a representation that was staged by PreRender in a single
// commit point: the status code is sent together with the buffered body, so
// the client never observes a partial response produced by a later failure.
//
// The Content-Type was already written into w's header map during
// PreRender. An empty buffer commits headers only. Callers are responsible
// for bodyless statuses (204/304/1xx); the production http.Server strips the
// body of HEAD responses itself.
func Commit(w http.ResponseWriter, code int, buf *bytes.Buffer) error {
	w.WriteHeader(code)
	if buf == nil || buf.Len() == 0 {
		return nil
	}
	_, err := w.Write(buf.Bytes())
	return err
}

// safeErrorContentType is the Content-Type of the consistent error
// representation used when a non-streaming representation cannot be encoded.
const safeErrorContentType = "text/plain; charset=utf-8"

// WriteSafeError commits a uniform error representation. It is only called
// before any response has been committed, so it is free to replace the
// intended status code and Content-Type.
func WriteSafeError(w http.ResponseWriter, code int, message string) error {
	h := w.Header()
	h.Set("Content-Type", safeErrorContentType)
	h.Del("Content-Length")
	w.WriteHeader(code)
	_, err := w.Write([]byte(message))
	return err
}
