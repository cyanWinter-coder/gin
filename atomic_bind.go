// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin/binding"
)

// ShouldBindMulti converges query parameters, the form body, request
// headers and the JSON request body into obj as ONE atomic binding result.
//
// Every source is decoded into a detached working copy and tag defaults are
// filled before the validator runs. The caller's struct is updated only
// after all sources decode cleanly and validation passes; on any failure the
// struct keeps its previous value and the returned error is usually a
// binding.FieldErrors collection with stable dotted field paths.
//
// When the same destination field is reachable from several sources, the
// canonical priority is (later wins):
//
//	query < form < header < JSON
//
// Unknown keys (query/form/header/JSON) and duplicate JSON object keys are
// reported as diagnosable binding.FieldError values. The request body is
// read at most once per request and cached under BodyBytesKey, so calling
// the body-aware binders repeatedly (or reading the raw body first) cannot
// hit an exhausted stream. Decoding stops promptly when the request context
// is canceled (for example the client disconnects).
//
// This is an additive entry point; the existing ShouldBind* methods keep
// their historical single-source behavior.
func (c *Context) ShouldBindMulti(obj any, opts ...binding.MultiBindOption) error {
	body, err := c.multiBindBody()
	if err != nil {
		return err
	}
	return binding.BindMultiBody(c.Request, obj, body, opts...)
}

// BindMulti is the Must-style counterpart of ShouldBindMulti: on binding
// failure it aborts the request with HTTP 400 (or 413 for a body too large)
// and records an ErrorTypeBind error, mirroring MustBindWith.
func (c *Context) BindMulti(obj any, opts ...binding.MultiBindOption) error {
	if err := c.ShouldBindMulti(obj, opts...); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			c.AbortWithError(http.StatusRequestEntityTooLarge, err).SetType(ErrorTypeBind) //nolint: errcheck
		} else {
			c.AbortWithError(http.StatusBadRequest, err).SetType(ErrorTypeBind) //nolint: errcheck
		}
		return err
	}
	return nil
}

// ShouldBindAtomic is an alias for ShouldBindMulti emphasizing the atomic
// commit guarantee.
func (c *Context) ShouldBindAtomic(obj any, opts ...binding.MultiBindOption) error {
	return c.ShouldBindMulti(obj, opts...)
}

// BindAtomic is the Must-style alias for BindMulti.
func (c *Context) BindAtomic(obj any, opts ...binding.MultiBindOption) error {
	return c.BindMulti(obj, opts...)
}

// ShouldBindAll is an alias for ShouldBindMulti (all four sources).
func (c *Context) ShouldBindAll(obj any, opts ...binding.MultiBindOption) error {
	return c.ShouldBindMulti(obj, opts...)
}

// BindAll is the Must-style alias for BindMulti.
func (c *Context) BindAll(obj any, opts ...binding.MultiBindOption) error {
	return c.BindMulti(obj, opts...)
}

// ShouldBindMultiSource is a role-named alias for ShouldBindMulti.
func (c *Context) ShouldBindMultiSource(obj any, opts ...binding.MultiBindOption) error {
	return c.ShouldBindMulti(obj, opts...)
}

// BindMultiSource is the Must-style alias for BindMulti.
func (c *Context) BindMultiSource(obj any, opts ...binding.MultiBindOption) error {
	return c.BindMulti(obj, opts...)
}

// ShouldBindStrictJSON binds only the JSON body and rejects fields unknown
// to obj, collecting every locatable problem as binding.FieldErrors. It is
// the per-request strict counterpart of ShouldBindJSON; the converged
// ShouldBindMulti already applies strict diagnostics to every source.
func (c *Context) ShouldBindStrictJSON(obj any) error {
	return c.ShouldBindWith(obj, binding.StrictJSON)
}

// BindStrictJSON is the Must-style counterpart of ShouldBindStrictJSON.
func (c *Context) BindStrictJSON(obj any) error {
	return c.MustBindWith(obj, binding.StrictJSON)
}

// ShouldBindStrictForm binds query/form/multipart data and rejects keys
// unknown to obj, collecting every locatable problem as
// binding.FieldErrors. It is the per-request strict counterpart of
// ShouldBindQuery/ShouldBindForm.
func (c *Context) ShouldBindStrictForm(obj any) error {
	return c.ShouldBindWith(obj, binding.StrictForm)
}

// BindStrictForm is the Must-style counterpart of ShouldBindStrictForm.
func (c *Context) BindStrictForm(obj any) error {
	return c.MustBindWith(obj, binding.StrictForm)
}

// EnableFormDisallowUnknownFields turns on binding.EnableFormDisallowUnknownFields
// so that form, query and multipart binding reject request keys which do not
// match any field of the destination struct. By default unknown form/query
// keys are ignored for backward compatibility. For a single request, use
// Context.ShouldBindStrictForm / Context.ShouldBindMulti instead.
func EnableFormDisallowUnknownFields() {
	binding.EnableFormDisallowUnknownFields = true
}

// multiBindBody returns the request body bytes, reusing the per-request
// BodyBytesKey cache populated by ShouldBindBodyWith or GetRawData. The
// read is interrupted when the request context is canceled.
func (c *Context) multiBindBody() ([]byte, error) {
	if cb, ok := c.Get(BodyBytesKey); ok {
		if body, ok := cb.([]byte); ok {
			return body, nil
		}
	}
	if c.Request == nil || c.Request.Body == nil {
		return nil, nil
	}
	body, err := readRequestBodyWithContext(c.Request.Context(), c.Request.Body)
	if err != nil {
		return nil, err
	}
	c.Set(BodyBytesKey, body)
	return body, nil
}

// readRequestBodyWithContext reads r in a goroutine and returns as soon as
// ctx is canceled, so a disconnected client cannot block binding on body
// I/O or keep decoding after the request is gone.
func readRequestBodyWithContext(ctx context.Context, r io.Reader) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	type readResult struct {
		body []byte
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		body, err := io.ReadAll(r)
		done <- readResult{body: body, err: err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-done:
		return res.body, res.err
	}
}
