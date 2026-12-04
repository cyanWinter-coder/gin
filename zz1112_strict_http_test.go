// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin/binding"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The gin-level configuration helper flips the binding package flag.
func TestZZ1112EnableFormDisallowUnknownFieldsHelper(t *testing.T) {
	old := binding.EnableFormDisallowUnknownFields
	binding.EnableFormDisallowUnknownFields = false
	t.Cleanup(func() { binding.EnableFormDisallowUnknownFields = old })

	assert.False(t, binding.EnableFormDisallowUnknownFields)
	EnableFormDisallowUnknownFields()
	assert.True(t, binding.EnableFormDisallowUnknownFields)
}

// The per-request strict Context helpers surface FieldErrors over HTTP.
func TestZZ1112HTTPStrictHelpers(t *testing.T) {
	r := New()
	r.POST("/strict-json", func(c *Context) {
		var req zz1112HTTPReq
		if err := c.ShouldBindStrictJSON(&req); err != nil {
			var fes binding.FieldErrors
			if errors.As(err, &fes) {
				c.JSON(http.StatusBadRequest, H{"errors": fes})
				return
			}
			c.JSON(http.StatusBadRequest, H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, req)
	})
	r.POST("/strict-form", func(c *Context) {
		var req zz1112HTTPReq
		if err := c.ShouldBindStrictForm(&req); err != nil {
			var fes binding.FieldErrors
			if errors.As(err, &fes) {
				c.JSON(http.StatusBadRequest, H{"errors": fes})
				return
			}
			c.JSON(http.StatusBadRequest, H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, req)
	})

	// Strict JSON rejects an unknown key.
	w := zz1112Serve(t, r, http.MethodPost, "/strict-json",
		`{"name":"bob","age":20,"nope":1}`, MIMEJSON, nil)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	fes := zz1112FieldErrors(t, w)
	require.NotEmpty(t, fes)
	assert.Equal(t, binding.FieldErrorUnknownField, fes[0].Kind)
	assert.Equal(t, "nope", fes[0].Key)

	// Strict form rejects an unknown query key while valid fields bind.
	w2 := zz1112Serve(t, r, http.MethodPost, "/strict-form?name=alice&age=30&xunknown=1",
		"", "", nil)
	assert.Equal(t, http.StatusBadRequest, w2.Code)
	fes2 := zz1112FieldErrors(t, w2)
	var found bool
	for _, fe := range fes2 {
		if fe.Key == "xunknown" && fe.Kind == binding.FieldErrorUnknownField {
			found = true
		}
	}
	assert.True(t, found, "unknown query key reported: %s", w2.Body.String())

	// Valid strict payloads succeed.
	w3 := zz1112Serve(t, r, http.MethodPost, "/strict-json",
		`{"name":"carol","age":40}`, MIMEJSON, nil)
	require.Equal(t, http.StatusOK, w3.Code, w3.Body.String())
	var got zz1112HTTPReq
	require.NoError(t, json.Unmarshal(w3.Body.Bytes(), &got))
	assert.Equal(t, "carol", got.Name)

	w4 := zz1112Serve(t, r, http.MethodPost, "/strict-form?name=dave&age=28", "", "", nil)
	require.Equal(t, http.StatusOK, w4.Code, w4.Body.String())
}

// The Must-style strict helper aborts with 400 on unknown fields.
func TestZZ1112HTTPBindStrictJSONAborts(t *testing.T) {
	r := New()
	success := false
	r.POST("/bind-strict-json", func(c *Context) {
		var req zz1112HTTPReq
		if err := c.BindStrictJSON(&req); err != nil {
			return
		}
		success = true
		c.JSON(http.StatusOK, req)
	})

	w := zz1112Serve(t, r, http.MethodPost, "/bind-strict-json",
		`{"name":"bob","unknown":true}`, MIMEJSON, nil)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.False(t, success)
}
