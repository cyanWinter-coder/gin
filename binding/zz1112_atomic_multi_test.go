// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package binding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// zz1112MultiReq models the realistic reproduction shape: URL query and
// headers plus a JSON body, with fields carrying every relevant tag.
type zz1112MultiReq struct {
	Page   int    `form:"page" json:"page" header:"X-Page"`
	Name   string `form:"name" json:"name" header:"X-Name"`
	Age    int    `form:"age" json:"age" binding:"gte=0"`
	Token  string `header:"X-Token" json:"token"`
	QOnly  string `form:"qonly" json:"qonly"`
	Trace  string `header:"X-Trace"`
	Scroll string `form:"scroll,default=top" json:"scroll"`
}

type zz1112FormPriorityReq struct {
	Name string `form:"name" header:"X-Name"`
	Page int    `form:"page" header:"X-Page"`
	City string `form:"city"`
	Age  int    `form:"age"`
}

type zz1112MapMergeReq struct {
	FormOnly string `form:"form_only" json:"form_only"`
	JSONOnly string `json:"json_only"`
}

type zz1112ValidationReq struct {
	Name string `json:"name" form:"name" binding:"required"`
	Age  int    `json:"age" form:"age" binding:"gte=18"`
}

type zz1112ConvertReq struct {
	Age   int `form:"age" json:"age"`
	Count int `form:"count" json:"count"`
}

type zz1112UnknownReq struct {
	Name string `form:"name" json:"name"`
}

type zz1112DupNest struct {
	City string `json:"city"`
}

type zz1112DupItem struct {
	ID int `json:"id"`
}

type zz1112DupReq struct {
	Name  string          `json:"name"`
	Nest  zz1112DupNest   `json:"nest"`
	Items []zz1112DupItem `json:"items"`
}

type zz1112DefaultReq struct {
	Level  string `form:"level,default=user"`
	Note   string `form:"note"`
	Count  int    `form:"count,default=7"`
	Header string `header:"X-Level"`
}

type zz1112HeaderReq struct {
	Trace string `header:"x-trace-id"`
}

type zz1112RetryReq struct {
	Age  int    `form:"age" json:"age" binding:"gte=18"`
	Name string `form:"name" json:"name"`
}

// zz1112NewRequest builds a request with an optional body string and content
// type and arbitrary headers.
func zz1112NewRequest(t *testing.T, target, contentType, body string, headers map[string]string) *http.Request {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request := httptest.NewRequest(http.MethodPost, target, reader)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		request.Header.Set(k, v)
	}
	return request
}

// The realistic four-mechanism request (query + headers + JSON body; the
// form-tag query mapping is the "form" source for a JSON request) decodes
// atomically and follows query < header < JSON priority.
func TestZZ1112BindMultiAllSourcesPriority(t *testing.T) {
	request := zz1112NewRequest(t,
		"/multi?page=2&name=query-name&qonly=from-query",
		MIMEJSON,
		`{"name":"json-name","page":9,"token":"json-token","age":30}`,
		map[string]string{
			"X-Name":  "header-name",
			"X-Page":  "7",
			"X-Token": "head-token",
			"X-Trace": "trace-hdr",
		})

	var got zz1112MultiReq
	require.NoError(t, BindMulti(request, &got))

	assert.Equal(t, 9, got.Page, "JSON page overrides header/query")
	assert.Equal(t, "json-name", got.Name, "JSON name wins over header/query")
	assert.Equal(t, 30, got.Age, "JSON field is bound")
	assert.Equal(t, "json-token", got.Token, "JSON token overrides header")
	assert.Equal(t, "from-query", got.QOnly, "query-only field survives the JSON layer")
	assert.Equal(t, "trace-hdr", got.Trace, "header-only field is bound")
	assert.Equal(t, "top", got.Scroll, "form default is filled before validation")
}

// A urlencoded form body is a distinct layer above the query string and
// below headers; every conflict follows the canonical order.
func TestZZ1112BindMultiFormBodyPriority(t *testing.T) {
	request := zz1112NewRequest(t,
		"/form?name=query-name&page=1&city=london",
		MIMEPOSTForm,
		"name=form-name&page=5&city=paris&age=30",
		map[string]string{"X-Name": "header-name", "X-Page": "7"})

	var got zz1112FormPriorityReq
	require.NoError(t, BindMulti(request, &got))

	assert.Equal(t, "header-name", got.Name, "header overrides form body and query")
	assert.Equal(t, 7, got.Page, "header overrides form body and query")
	assert.Equal(t, "paris", got.City, "form body overrides query")
	assert.Equal(t, 30, got.Age, "form-only field is bound")
}

// At the binding API level a form map and a JSON body can be merged in one
// converged call even though a wire request carries one body.
func TestZZ1112BindMultiMergesFormMapAndJSON(t *testing.T) {
	request := zz1112NewRequest(t, "/merge", MIMEJSON, `{"json_only":"j"}`, nil)
	request.PostForm = url.Values{"form_only": {"f"}}

	var got zz1112MapMergeReq
	require.NoError(t, BindMulti(request, &got))
	assert.Equal(t, "f", got.FormOnly)
	assert.Equal(t, "j", got.JSONOnly)
}

// Multipart form values flow through the multipart setter in the form layer.
func TestZZ1112BindMultiMultipartValues(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	require.NoError(t, mw.WriteField("name", "multi-name"))
	require.NoError(t, mw.WriteField("age", "33"))
	require.NoError(t, mw.Close())

	request := httptest.NewRequest(http.MethodPost, "/mp", &buf)
	request.Header.Set("Content-Type", mw.FormDataContentType())

	var got zz1112FormPriorityReq
	require.NoError(t, BindMulti(request, &got))
	assert.Equal(t, "multi-name", got.Name)
	assert.Equal(t, 33, got.Age)
}

// The Multi / Atomic / All Binding values and BindAtomic behave identically.
func TestZZ1112MultiBinderAliases(t *testing.T) {
	request := zz1112NewRequest(t, "/?name=alias", MIMEJSON, `{"age":21}`, nil)
	var got zz1112MultiReq
	require.NoError(t, Multi.Bind(request, &got))
	assert.Equal(t, "alias", got.Name)
	assert.Equal(t, 21, got.Age)

	request2 := zz1112NewRequest(t, "/?name=atomic", MIMEJSON, `{"age":22}`, nil)
	var got2 zz1112MultiReq
	require.NoError(t, Atomic.Bind(request2, &got2))
	assert.Equal(t, "atomic", got2.Name)

	request3 := zz1112NewRequest(t, "/?name=all", MIMEJSON, `{"age":23}`, nil)
	var got3 zz1112MultiReq
	require.NoError(t, All.Bind(request3, &got3))
	assert.Equal(t, "all", got3.Name)

	var aliasTarget zz1112MultiReq
	aliasReq := zz1112NewRequest(t, "/?name=fn", MIMEJSON, `{}`, nil)
	require.NoError(t, BindAtomic(aliasReq, &aliasTarget))
	assert.Equal(t, "fn", aliasTarget.Name)
}

// A validation failure returns stable field paths and never commits the
// shadow to the caller's object, which keeps its previous value.
func TestZZ1112BindMultiValidationFailureAtomic(t *testing.T) {
	original := zz1112ValidationReq{Name: "preexisting"}
	obj := original

	request := zz1112NewRequest(t, "/", MIMEJSON, `{"name":"","age":20}`, nil)
	err := BindMulti(request, &obj)
	require.Error(t, err)

	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	require.Len(t, fes, 1)
	assert.Equal(t, "name", fes[0].Field)
	assert.Equal(t, FieldErrorValidation, fes[0].Kind)
	assert.Contains(t, fes[0].Message, "required")

	// The caller's object is untouched.
	assert.Equal(t, original, obj)
}

// Conversion errors from query are collected with tag-key paths and
// preserve the underlying parse error via Unwrap.
func TestZZ1112BindMultiConversionErrors(t *testing.T) {
	obj := zz1112ConvertReq{}
	request := zz1112NewRequest(t, "/?age=bad&count=worse", "", "", nil)
	err := BindMulti(request, &obj)
	require.Error(t, err)

	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	require.Len(t, fes, 2)
	assert.Equal(t, "age", fes[0].Field)
	assert.Equal(t, FieldErrorInvalidValue, fes[0].Kind)
	assert.Contains(t, fes[0].Message, `parsing "bad"`)
	assert.Equal(t, "count", fes[1].Field)
	assert.Contains(t, fes[1].Message, `parsing "worse"`)

	var numErr *strconv.NumError
	assert.True(t, errors.As(err, &numErr), "underlying strconv error must remain reachable")
	assert.Equal(t, 0, obj.Age)
	assert.Equal(t, 0, obj.Count)
}

// Unknown keys from query/form/JSON are all reported with their raw keys.
func TestZZ1112BindMultiUnknownFields(t *testing.T) {
	// JSON unknown.
	var jsonObj zz1112UnknownReq
	jsonReq := zz1112NewRequest(t, "/", MIMEJSON, `{"name":"a","json_unknown":1}`, nil)
	err := BindMulti(jsonReq, &jsonObj)
	require.Error(t, err)
	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	var unknowns []*FieldError
	for _, fe := range fes {
		if fe.Kind == FieldErrorUnknownField {
			unknowns = append(unknowns, fe)
		}
	}
	require.Len(t, unknowns, 1)
	assert.Equal(t, "json_unknown", unknowns[0].Key)
	assert.Contains(t, unknowns[0].Message, `unknown field "json_unknown"`)

	// Query/form unknown in one urlencoded request.
	obj := zz1112UnknownReq{}
	request := zz1112NewRequest(t, "/?name=a&query_unknown=1", MIMEPOSTForm,
		"form_unknown=2&name=b", nil)
	err = BindMulti(request, &obj)
	require.Error(t, err)
	require.ErrorAs(t, err, &fes)
	keys := map[string]bool{}
	for _, fe := range fes {
		if fe.Kind == FieldErrorUnknownField {
			keys[fe.Key] = true
		}
	}
	assert.True(t, keys["query_unknown"], "query unknown key reported: %v", keys)
	assert.True(t, keys["form_unknown"], "form unknown key reported: %v", keys)
	assert.Equal(t, zz1112UnknownReq{}, obj, "failed bind must not mutate destination")
}

// Duplicate JSON keys are diagnosed with a stable path and block commit.
func TestZZ1112BindMultiDuplicateJSONKeys(t *testing.T) {
	obj := zz1112DupReq{}
	payload := `{"name":"a","name":"b","nest":{"city":"x","city":"y"},"items":[{"id":1},{"id":2,"id":3}]}`
	request := zz1112NewRequest(t, "/", MIMEJSON, payload, nil)
	err := BindMulti(request, &obj)
	require.Error(t, err)

	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	var dups []*FieldError
	for _, fe := range fes {
		if fe.Kind == FieldErrorDuplicateKey {
			dups = append(dups, fe)
		}
	}
	require.Len(t, dups, 3)
	assert.Equal(t, "name", dups[0].Field)
	assert.Equal(t, "name", dups[0].Key)
	assert.Equal(t, "nest.city", dups[1].Field)
	assert.Equal(t, "items[1].id", dups[2].Field)
	assert.Contains(t, dups[0].Message, `duplicate JSON key "name"`)
	assert.Equal(t, zz1112DupReq{}, obj)
}

// A canceled request context stops binding before any decode and leaves the
// destination untouched.
func TestZZ1112BindMultiPreCanceled(t *testing.T) {
	obj := zz1112UnknownReq{Name: "keep"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"x"}`)).WithContext(ctx)
	request.Header.Set("Content-Type", MIMEJSON)

	err := BindMulti(request, &obj)
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled), "expected context.Canceled, got %v", err)
	assert.Equal(t, "keep", obj.Name)
}

// Cancellation while the body is still being read returns promptly instead
// of decoding the rest of the request.
func TestZZ1112BindMultiCancelDuringBodyRead(t *testing.T) {
	pr, pw := io.Pipe()
	request := httptest.NewRequest(http.MethodPost, "/", pr)
	ctx, cancel := context.WithCancel(context.Background())
	request = request.WithContext(ctx)
	defer pw.Close()

	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
		_ = pw.Close()
	}()

	obj := zz1112UnknownReq{}
	start := time.Now()
	err := BindMulti(request, &obj)
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled), "got %v", err)
	assert.Less(t, elapsed, 5*time.Second, "canceled bind must return promptly")
	assert.Equal(t, zz1112UnknownReq{}, obj)
}

// Repeated operations: a failed retry leaves the last committed value; a
// later successful call commits the new result.
func TestZZ1112BindMultiRepeatAndRetry(t *testing.T) {
	obj := zz1112RetryReq{}

	// First request succeeds.
	first := zz1112NewRequest(t, "/?age=30&name=first", MIMEJSON, `{}`, nil)
	require.NoError(t, BindMulti(first, &obj))
	assert.Equal(t, zz1112RetryReq{Age: 30, Name: "first"}, obj)

	// Second request fails conversion: the previous committed value survives.
	bad := zz1112NewRequest(t, "/?age=bad&name=second", MIMEJSON, `{}`, nil)
	err := BindMulti(bad, &obj)
	require.Error(t, err)
	assert.Equal(t, zz1112RetryReq{Age: 30, Name: "first"}, obj, "failed repeat must not create half-updated state")

	// Retry with a valid request commits fresh values.
	good := zz1112NewRequest(t, "/?age=41&name=retry", MIMEJSON, `{}`, nil)
	require.NoError(t, BindMulti(good, &obj))
	assert.Equal(t, zz1112RetryReq{Age: 41, Name: "retry"}, obj)
}

// A failed validation after a successful commit preserves the baseline.
func TestZZ1112BindMultiFailureThenSuccessOnSameObject(t *testing.T) {
	obj := zz1112RetryReq{Age: 100}
	bad := zz1112NewRequest(t, "/", MIMEJSON, `{"age":5}`, nil)
	err := BindMulti(bad, &obj)
	require.Error(t, err)
	assert.Equal(t, 100, obj.Age, "validation failure must preserve baseline")

	good := zz1112NewRequest(t, "/", MIMEJSON, `{"age":25}`, nil)
	require.NoError(t, BindMulti(good, &obj))
	assert.Equal(t, 25, obj.Age)
}

// Empty values and tag defaults keep their historical semantics.
func TestZZ1112BindMultiEmptyAndDefaults(t *testing.T) {
	obj := zz1112DefaultReq{}
	request := zz1112NewRequest(t, "/?level=&note=&count=", "", "",
		map[string]string{"X-Level": ""})
	require.NoError(t, BindMulti(request, &obj))
	// Explicit empty falls back to the tag default for scalar form fields,
	// matching setByForm's historical behavior.
	assert.Equal(t, "user", obj.Level)
	assert.Equal(t, "", obj.Note)
	assert.Equal(t, 7, obj.Count)
	assert.Equal(t, "", obj.Header)

	// No source mentions the fields: defaults still apply.
	obj2 := zz1112DefaultReq{}
	empty := zz1112NewRequest(t, "/", MIMEJSON, `{}`, nil)
	require.NoError(t, BindMulti(empty, &obj2))
	assert.Equal(t, "user", obj2.Level)
	assert.Equal(t, 7, obj2.Count)
}

// Header tag matching is case-insensitive at the HTTP key level even when
// the tag itself is written in a different case.
func TestZZ1112BindMultiHeaderCanonicalization(t *testing.T) {
	obj := zz1112HeaderReq{}
	request := zz1112NewRequest(t, "/", "", "", map[string]string{"X-Trace-Id": "abc-123"})
	require.NoError(t, BindMulti(request, &obj))
	assert.Equal(t, "abc-123", obj.Trace)
}

// FieldErrors serializes as a JSON array with the stable contract tags.
func TestZZ1112FieldErrorsJSONShape(t *testing.T) {
	fes := FieldErrors{
		newFieldError("age", "age", FieldErrorInvalidValue, errors.New(`parsing "bad"`)),
	}
	data, err := json.Marshal(fes)
	require.NoError(t, err)
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Len(t, decoded, 1)
	assert.Equal(t, "age", decoded[0]["field"])
	assert.Equal(t, "age", decoded[0]["key"])
	assert.Equal(t, FieldErrorInvalidValue, decoded[0]["kind"])
	assert.Contains(t, decoded[0]["message"], `parsing "bad"`)
}

// The option to disable strict unknown/duplicate reporting keeps the lenient
// path available for callers that want the historical ignore behavior.
func TestZZ1112BindMultiLenientOption(t *testing.T) {
	obj := zz1112UnknownReq{}
	request := zz1112NewRequest(t, "/", MIMEJSON, `{"name":"a","extra":1}`, nil)
	err := BindMulti(request, &obj,
		WithStrictUnknownFields(false), WithDetectDuplicateJSONKeys(false))
	require.NoError(t, err)
	assert.Equal(t, "a", obj.Name)
}
