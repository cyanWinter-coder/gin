// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin/binding"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// zz1112HTTPReq is the handler-level request shape for the reproduction
// tests of the atomic multi-source binding.
type zz1112HTTPReq struct {
	Name  string `form:"name" json:"name" header:"X-Name" binding:"required"`
	Age   int    `form:"age" json:"age" header:"X-Age" binding:"gte=18"`
	Page  int    `form:"page" json:"page" header:"X-Page"`
	Token string `header:"X-Token" json:"token"`
}

func zz1112Serve(t *testing.T, r *Engine, method, target string, body string, contentType string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	r.ServeHTTP(w, req)
	return w
}

func zz1112FieldErrors(t *testing.T, w *httptest.ResponseRecorder) binding.FieldErrors {
	t.Helper()
	var resp struct {
		Errors binding.FieldErrors `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	return resp.Errors
}

// The headline reproduction: one endpoint reads query, headers and a JSON
// body through the converged binder. A validation failure yields 400 with
// stable field paths and the handler's object stays at its original value.
func TestZZ1112HTTPAtomicMultiValidationFailure(t *testing.T) {
	r := New()
	var captured zz1112HTTPReq
	r.POST("/bind", func(c *Context) {
		var req zz1112HTTPReq
		req.Name = "handler-baseline" // prove the binder never partially overwrites
		captured = req
		if err := c.ShouldBindMulti(&req); err != nil {
			var fes binding.FieldErrors
			if errors.As(err, &fes) {
				// Echo the destination as seen at failure time.
				c.JSON(http.StatusBadRequest, H{"errors": fes, "snapshot": req})
				return
			}
			c.JSON(http.StatusBadRequest, H{"error": err.Error()})
			return
		}
		captured = req
		c.JSON(http.StatusOK, req)
	})

	// name is present-but-empty (required fails), age=5 (<18 fails).
	w := zz1112Serve(t, r, http.MethodPost, "/bind?page=2&name=query-name",
		`{"name":"","age":5,"token":"jwt"}`, MIMEJSON,
		map[string]string{"X-Age": "99", "X-Token": "hdr"})

	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	fes := zz1112FieldErrors(t, w)
	require.NotEmpty(t, fes)

	fields := fes.Fields()
	assert.Contains(t, fields, "name")
	assert.Contains(t, fields, "age")
	for _, fe := range fes {
		assert.Equal(t, binding.FieldErrorValidation, fe.Kind)
	}

	var body struct {
		Snapshot zz1112HTTPReq `json:"snapshot"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "handler-baseline", body.Snapshot.Name,
		"failed atomic bind must leave the destination at its original value")
	assert.Equal(t, 0, body.Snapshot.Age)
	assert.Equal(t, 0, body.Snapshot.Page)
	assert.Equal(t, "", body.Snapshot.Token)
	_ = captured
}

// A fully valid mixed request binds every source and applies priority.
func TestZZ1112HTTPAtomicMultiSuccessPriority(t *testing.T) {
	r := New()
	var success bool
	r.POST("/bind", func(c *Context) {
		var req zz1112HTTPReq
		if err := c.ShouldBindMulti(&req); err != nil {
			c.JSON(http.StatusBadRequest, H{"errors": err.Error()})
			return
		}
		success = true
		c.JSON(http.StatusOK, req)
	})

	w := zz1112Serve(t, r, http.MethodPost, "/bind?page=2&name=query-name",
		`{"name":"json-name","age":30,"token":"json-token"}`, MIMEJSON,
		map[string]string{"X-Name": "header-name", "X-Age": "40", "X-Page": "7", "X-Token": "hdr-token"})

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.True(t, success)
	var got zz1112HTTPReq
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, "json-name", got.Name, "JSON wins over header/query")
	assert.Equal(t, 30, got.Age, "JSON age wins over header X-Age")
	assert.Equal(t, 7, got.Page, "header X-Page wins over query page; JSON omits page")
	assert.Equal(t, "json-token", got.Token, "JSON token wins over header")
}

// Unknown fields and duplicate JSON keys are diagnosable over HTTP and the
// success path never runs.
func TestZZ1112HTTPAtomicMultiUnknownAndDuplicate(t *testing.T) {
	r := New()
	var reached bool
	r.POST("/strict", func(c *Context) {
		var req zz1112HTTPReq
		if err := c.ShouldBindMulti(&req); err != nil {
			var fes binding.FieldErrors
			if errors.As(err, &fes) {
				c.JSON(http.StatusBadRequest, H{"errors": fes})
				return
			}
			c.JSON(http.StatusBadRequest, H{"error": err.Error()})
			return
		}
		reached = true
		c.JSON(http.StatusOK, req)
	})

	// Unknown JSON field.
	w := zz1112Serve(t, r, http.MethodPost, "/strict",
		`{"name":"bob","age":20,"extra":1}`, MIMEJSON, nil)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	fes := zz1112FieldErrors(t, w)
	var kinds []string
	for _, fe := range fes {
		kinds = append(kinds, fe.Kind)
		assert.Equal(t, binding.FieldErrorUnknownField, fe.Kind)
		assert.Equal(t, "extra", fe.Key)
	}
	assert.Contains(t, kinds, binding.FieldErrorUnknownField)
	assert.False(t, reached)

	// Duplicate JSON key.
	w2 := zz1112Serve(t, r, http.MethodPost, "/strict",
		`{"name":"a","name":"b","age":20}`, MIMEJSON, nil)
	assert.Equal(t, http.StatusBadRequest, w2.Code)
	fes2 := zz1112FieldErrors(t, w2)
	var dup *binding.FieldError
	for _, fe := range fes2 {
		if fe.Kind == binding.FieldErrorDuplicateKey {
			dup = fe
		}
	}
	require.NotNil(t, dup, "duplicate key error expected: %s", w2.Body.String())
	assert.Equal(t, "name", dup.Field)
	assert.False(t, reached)
}

// The Must-style alias aborts with 400 and does not run the success response.
func TestZZ1112HTTPBindAtomicAborts(t *testing.T) {
	r := New()
	var success bool
	r.POST("/must", func(c *Context) {
		var req zz1112HTTPReq
		if err := c.BindAtomic(&req); err != nil {
			return
		}
		success = true
		c.JSON(http.StatusOK, req)
	})

	w := zz1112Serve(t, r, http.MethodPost, "/must",
		`{"name":"bob","age":20,"unknown":true}`, MIMEJSON, nil)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.False(t, success)
}

// A failed request must not poison the engine: a later valid request on the
// same Engine/route succeeds and binds fresh values.
func TestZZ1112HTTPRepeatRequestsAfterFailure(t *testing.T) {
	r := New()
	r.POST("/bind", func(c *Context) {
		var req zz1112HTTPReq
		if err := c.ShouldBindMulti(&req); err != nil {
			c.JSON(http.StatusBadRequest, H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, req)
	})

	// First request: invalid (bad age conversion via query).
	w1 := zz1112Serve(t, r, http.MethodPost, "/bind?age=bad", "", "", nil)
	assert.Equal(t, http.StatusBadRequest, w1.Code)

	// Second request: valid.
	w2 := zz1112Serve(t, r, http.MethodPost, "/bind?name=alice&age=30&page=3",
		`{"token":"t"}`, MIMEJSON, map[string]string{"X-Token": "h"})
	require.Equal(t, http.StatusOK, w2.Code, w2.Body.String())
	var got zz1112HTTPReq
	require.NoError(t, json.Unmarshal(w2.Body.Bytes(), &got))
	assert.Equal(t, "alice", got.Name)
	assert.Equal(t, 30, got.Age)
	assert.Equal(t, 3, got.Page)
	assert.Equal(t, "t", got.Token, "JSON token wins over header")

	// Third request: another failure leaves the server healthy.
	w3 := zz1112Serve(t, r, http.MethodPost, "/bind",
		`{"name":"","age":1}`, MIMEJSON, nil)
	assert.Equal(t, http.StatusBadRequest, w3.Code)

	// Fourth: valid again.
	w4 := zz1112Serve(t, r, http.MethodPost, "/bind",
		`{"name":"carol","age":40}`, MIMEJSON, nil)
	require.Equal(t, http.StatusOK, w4.Code, w4.Body.String())
}

// Reading the raw body before binding must not starve the converged binder:
// GetRawData and ShouldBindMulti share the per-request body cache.
func TestZZ1112HTTPRawBodyThenMultiBind(t *testing.T) {
	r := New()
	r.POST("/raw", func(c *Context) {
		raw, err := c.GetRawData()
		if err != nil {
			c.JSON(http.StatusBadRequest, H{"error": err.Error()})
			return
		}
		var req zz1112HTTPReq
		if err := c.ShouldBindMulti(&req); err != nil {
			c.JSON(http.StatusBadRequest, H{"error": err.Error(), "raw": string(raw)})
			return
		}
		c.JSON(http.StatusOK, H{"req": req, "rawLen": len(raw)})
	})

	body := `{"name":"raw-user","age":25}`
	w := zz1112Serve(t, r, http.MethodPost, "/raw", body, MIMEJSON, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp struct {
		Req    zz1112HTTPReq `json:"req"`
		RawLen int           `json:"rawLen"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "raw-user", resp.Req.Name)
	assert.Equal(t, 25, resp.Req.Age)
	assert.Equal(t, len(body), resp.RawLen)
}

// A canceled request context makes the Context-level multi bind return
// context.Canceled without mutating the destination.
func TestZZ1112ContextMultiBindCanceled(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := CreateTestContext(w)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"x"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", MIMEJSON)
	c.Request = req

	obj := zz1112HTTPReq{Name: "baseline"}
	err := c.ShouldBindMulti(&obj)
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled), "got %v", err)
	assert.Equal(t, "baseline", obj.Name)
}

// Concurrent requests through one engine all bind correctly (no shared
// binding state leaks between requests).
func TestZZ1112HTTPConcurrentRequests(t *testing.T) {
	r := New()
	r.POST("/bind", func(c *Context) {
		var req zz1112HTTPReq
		if err := c.ShouldBindMulti(&req); err != nil {
			c.JSON(http.StatusBadRequest, H{"error": err.Error()})
			return
		}
		time.Sleep(2 * time.Millisecond)
		c.JSON(http.StatusOK, req)
	})

	const n = 16
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			w := httptest.NewRecorder()
			name := "user-" + strings.Repeat("x", i%4)
			body := `{"name":"` + name + `","age":20}`
			req := httptest.NewRequest(http.MethodPost, "/bind", strings.NewReader(body))
			req.Header.Set("Content-Type", MIMEJSON)
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				errCh <- errors.New(w.Body.String())
				return
			}
			var got zz1112HTTPReq
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				errCh <- err
				return
			}
			if got.Name != name {
				errCh <- errors.New("name mismatch: " + got.Name)
				return
			}
			errCh <- nil
		}(i)
	}
	for i := 0; i < n; i++ {
		require.NoError(t, <-errCh)
	}
}
