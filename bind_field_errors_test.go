// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin/binding"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type uid982FieldErrorFormReq struct {
	Name  string `form:"name" json:"name"`
	Age   int    `form:"age" json:"age"`
	Count int    `form:"count" json:"count"`
}

type uid982FieldErrorJSONReq struct {
	Name string `json:"name" binding:"required"`
	Age  int    `json:"age" binding:"gte=18"`
}

// A form request with two invalid fields returns all locatable errors in the
// response and never reaches the handler's success path.
func TestHTTPFormBindReturnsAllFieldErrors(t *testing.T) {
	r := New()
	var reached bool
	r.POST("/form", func(c *Context) {
		var req uid982FieldErrorFormReq
		if err := c.ShouldBind(&req); err != nil {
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

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/form?name=alice&age=bad&count=worse", bytes.NewReader(nil))
	req.Header.Set("Content-Type", MIMEPOSTForm)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.False(t, reached, "handler success path must not run on binding failure")

	var resp struct {
		Errors []struct {
			Field   string `json:"field"`
			Kind    string `json:"kind"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Errors, 2)
	assert.Equal(t, "age", resp.Errors[0].Field)
	assert.Contains(t, resp.Errors[0].Message, `parsing "bad"`)
	assert.Equal(t, "count", resp.Errors[1].Field)
	assert.Contains(t, resp.Errors[1].Message, `parsing "worse"`)
}

// Strict form binding rejects unknown keys and reports them structurally.
func TestHTTPShouldBindStrictFormUnknownFields(t *testing.T) {
	r := New()
	r.POST("/strict-form", func(c *Context) {
		var req uid982FieldErrorFormReq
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

	w := httptest.NewRecorder()
	body := "name=alice&age=30&unknown_one=1&unknown_two=2"
	req := httptest.NewRequest(http.MethodPost, "/strict-form", strings.NewReader(body))
	req.Header.Set("Content-Type", MIMEPOSTForm)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	var resp struct {
		Errors []binding.FieldError `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Errors, 2)
	assert.ElementsMatch(t, []string{"unknown_one", "unknown_two"},
		[]string{resp.Errors[0].Key, resp.Errors[1].Key})
	for _, fe := range resp.Errors {
		assert.Equal(t, binding.FieldErrorUnknownField, fe.Kind)
	}
}

// Strict JSON collects multiple unknown fields (and validation errors are
// still reported through the same aggregate contract).
func TestHTTPShouldBindStrictJSONAllErrors(t *testing.T) {
	r := New()
	r.POST("/strict-json", func(c *Context) {
		var req uid982FieldErrorJSONReq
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

	// Two unknown fields plus two validation failures in one payload:
	// strict unknown detection runs in the binding phase and reports the
	// unknown keys together.
	w := httptest.NewRecorder()
	payload := `{"name":"","age":5,"extra_a":1,"extra_b":2}`
	req := httptest.NewRequest(http.MethodPost, "/strict-json", strings.NewReader(payload))
	req.Header.Set("Content-Type", MIMEJSON)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	var resp struct {
		Errors []binding.FieldError `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Len(t, resp.Errors, 2)
	for _, fe := range resp.Errors {
		assert.Equal(t, binding.FieldErrorUnknownField, fe.Kind)
	}
}

// c.BindStrictJSON (Must-style) aborts with 400 and does not run the success
// response.
func TestHTTPBindStrictJSONAborts(t *testing.T) {
	r := New()
	var success bool
	r.POST("/bind-strict-json", func(c *Context) {
		var req uid982FieldErrorFormReq
		if err := c.BindStrictJSON(&req); err != nil {
			return
		}
		success = true
		c.JSON(http.StatusOK, req)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/bind-strict-json",
		strings.NewReader(`{"name":"bob","unknown":true}`))
	req.Header.Set("Content-Type", MIMEJSON)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.False(t, success)
}

// The classic mixed-source pattern binds query parameters and a JSON body
// into the same struct; values from both sources must survive both calls.
func TestHTTPMixedQueryAndJSONBindingAccumulates(t *testing.T) {
	type mixedReq struct {
		Page int    `form:"page" json:"page"`
		Name string `form:"name" json:"name"`
		Age  int    `json:"age"`
	}

	r := New()
	r.POST("/mixed", func(c *Context) {
		var req mixedReq
		if err := c.ShouldBindQuery(&req); err != nil {
			c.JSON(http.StatusBadRequest, H{"stage": "query", "error": err.Error()})
			return
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, H{"stage": "json", "error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, req)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mixed?page=2&name=query-name",
		strings.NewReader(`{"age":30}`))
	req.Header.Set("Content-Type", MIMEJSON)
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var got mixedReq
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, 2, got.Page, "query value must survive the JSON bind")
	assert.Equal(t, "query-name", got.Name, "query value must survive the JSON bind")
	assert.Equal(t, 30, got.Age, "JSON body value must be bound")

	// A bad query value fails the first stage and never reaches JSON/handler success.
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/mixed?page=not-a-number",
		strings.NewReader(`{"age":30}`))
	req2.Header.Set("Content-Type", MIMEJSON)
	r.ServeHTTP(w2, req2)
	assert.Equal(t, http.StatusBadRequest, w2.Code)
	assert.Contains(t, w2.Body.String(), `"stage":"query"`)
}

// The gin-level configuration helper flips the binding package flag.
func TestEnableFormDisallowUnknownFieldsHelper(t *testing.T) {
	old := binding.EnableFormDisallowUnknownFields
	binding.EnableFormDisallowUnknownFields = false
	t.Cleanup(func() { binding.EnableFormDisallowUnknownFields = old })

	assert.False(t, binding.EnableFormDisallowUnknownFields)
	EnableFormDisallowUnknownFields()
	assert.True(t, binding.EnableFormDisallowUnknownFields)
}

// Valid requests through the new strict helpers still bind and reach the handler.
func TestHTTPStrictBindersAcceptValidPayloads(t *testing.T) {
	r := New()
	r.POST("/form-ok", func(c *Context) {
		var req uid982FieldErrorFormReq
		if err := c.ShouldBindStrictForm(&req); err != nil {
			c.JSON(http.StatusBadRequest, H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, req)
	})
	r.POST("/json-ok", func(c *Context) {
		var req uid982FieldErrorJSONReq
		if err := c.ShouldBindStrictJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, req)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/form-ok?name=alice&age=30&count=1", nil)
	req.Header.Set("Content-Type", MIMEPOSTForm)
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/json-ok", strings.NewReader(`{"name":"bob","age":20}`))
	req2.Header.Set("Content-Type", MIMEJSON)
	r.ServeHTTP(w2, req2)
	require.Equal(t, http.StatusOK, w2.Code, w2.Body.String())
}
