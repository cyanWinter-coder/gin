// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package binding

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type uid982CollectFormReq struct {
	Name  string   `form:"name"`
	Age   int      `form:"age"`
	Count int      `form:"count"`
	Tag   []string `form:"tag"`
}

func uid982FormRequest(t *testing.T, target string, body string, contentType string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return req
}

func uid982ResetFormStrict(t *testing.T) {
	t.Helper()
	old := EnableFormDisallowUnknownFields
	EnableFormDisallowUnknownFields = false
	t.Cleanup(func() { EnableFormDisallowUnknownFields = old })
}

// Multiple conversion errors across fields must all be collected with their
// field locators instead of returning only the first one.
func TestFormBindCollectsAllFieldErrors(t *testing.T) {
	uid982ResetFormStrict(t)

	req := uid982FormRequest(t, "/?name=alice&age=bad&count=also-bad", "", MIMEPOSTForm)
	obj := uid982CollectFormReq{}
	err := Form.Bind(req, &obj)
	require.Error(t, err)

	var fes FieldErrors
	require.ErrorAs(t, err, &fes, "expected FieldErrors, got %T: %v", err, err)
	require.Len(t, fes, 2)

	assert.Equal(t, "age", fes[0].Field)
	assert.Equal(t, "age", fes[0].Key)
	assert.Equal(t, FieldErrorInvalidValue, fes[0].Kind)
	assert.Contains(t, fes[0].Error(), `parsing "bad"`)

	assert.Equal(t, "count", fes[1].Field)
	assert.Contains(t, fes[1].Error(), `parsing "also-bad"`)

	assert.ElementsMatch(t, []string{"age", "count"}, fes.Fields())

	// Atomicity: the failed bind must not commit the partially shadow-bound
	// object to the caller's destination.
	assert.Equal(t, uid982CollectFormReq{}, obj)

	// The joined error text keeps every original message for log/response use.
	assert.Contains(t, err.Error(), "age")
	assert.Contains(t, err.Error(), "count")
	assert.Contains(t, err.Error(), `parsing "bad"`)
	assert.Contains(t, err.Error(), `parsing "also-bad"`)
}

// Unknown form keys are ignored by default (historical behavior) but rejected
// together with conversion errors when the strict configuration is on.
func TestFormUnknownFieldsPolicy(t *testing.T) {
	// Default: unknown keys are ignored and valid data binds.
	uid982ResetFormStrict(t)
	req := uid982FormRequest(t, "/?name=alice&extra=ignored&age=30", "", MIMEPOSTForm)
	obj := uid982CollectFormReq{}
	require.NoError(t, Form.Bind(req, &obj))
	assert.Equal(t, "alice", obj.Name)
	assert.Equal(t, 30, obj.Age)

	// Global strict configuration: all unknown keys are collected.
	EnableFormDisallowUnknownFields = true
	req = uid982FormRequest(t, "/?name=alice&extra1=x&extra2=y&age=30", "", MIMEPOSTForm)
	obj = uid982CollectFormReq{}
	err := Form.Bind(req, &obj)
	require.Error(t, err)

	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	var unknowns []*FieldError
	for _, fe := range fes {
		if fe.Kind == FieldErrorUnknownField {
			unknowns = append(unknowns, fe)
		}
	}
	require.Len(t, unknowns, 2)
	assert.Equal(t, "extra1", unknowns[0].Field)
	assert.Equal(t, "extra2", unknowns[1].Field)
	assert.Contains(t, unknowns[0].Error(), `unknown field "extra1"`)
	// Failed binding leaves the destination untouched.
	assert.Equal(t, uid982CollectFormReq{}, obj)

	// Strict mode also reports conversion errors and unknown fields together.
	req = uid982FormRequest(t, "/?age=bad&bogus=1", "", MIMEPOSTForm)
	obj = uid982CollectFormReq{}
	err = Form.Bind(req, &obj)
	require.Error(t, err)
	require.ErrorAs(t, err, &fes)
	kinds := map[string]int{}
	for _, fe := range fes {
		kinds[fe.Kind]++
	}
	assert.Equal(t, 1, kinds[FieldErrorInvalidValue])
	assert.Equal(t, 1, kinds[FieldErrorUnknownField])
}

// StrictForm is a per-request strict binder independent of the global flag.
func TestStrictFormBinder(t *testing.T) {
	uid982ResetFormStrict(t)
	assert.False(t, EnableFormDisallowUnknownFields)
	assert.Equal(t, "strict-form", StrictForm.Name())

	req := uid982FormRequest(t, "/?name=alice&nope=1&also=2", "", MIMEPOSTForm)
	obj := uid982CollectFormReq{}
	err := StrictForm.Bind(req, &obj)
	require.Error(t, err)

	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	assert.Len(t, fes, 2)
	assert.Equal(t, FieldErrorUnknownField, fes[0].Kind)
	assert.False(t, EnableFormDisallowUnknownFields, "per-request strict must not touch global config")

	// Known-only payload succeeds.
	req = uid982FormRequest(t, "/?name=bob&age=1&count=2&tag=a&tag=b", "", MIMEPOSTForm)
	obj = uid982CollectFormReq{}
	require.NoError(t, StrictForm.Bind(req, &obj))
	assert.Equal(t, "bob", obj.Name)
	assert.Equal(t, 1, obj.Age)
	assert.Equal(t, 2, obj.Count)
	assert.Equal(t, []string{"a", "b"}, obj.Tag)
}

// Query binding honors the same collection and strict policy.
func TestQueryCollectsErrorsAndDuplicateValues(t *testing.T) {
	uid982ResetFormStrict(t)

	req := httptest.NewRequest(http.MethodGet, "/?tag=a&tag=b&age=bad&count=worse", nil)
	obj := uid982CollectFormReq{}
	err := Query.Bind(req, &obj)
	require.Error(t, err)
	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	assert.Len(t, fes, 2)
	assert.Equal(t, []string(nil), obj.Tag) // atomic: nothing committed

	// Duplicate query values still bind to a slice as before.
	req = httptest.NewRequest(http.MethodGet, "/?tag=a&tag=b&name=dup", nil)
	obj = uid982CollectFormReq{}
	require.NoError(t, Query.Bind(req, &obj))
	assert.Equal(t, []string{"a", "b"}, obj.Tag)
	assert.Equal(t, "dup", obj.Name)

	// Strict query rejects unknown parameters.
	EnableFormDisallowUnknownFields = true
	req = httptest.NewRequest(http.MethodGet, "/?name=ok&mystery=1", nil)
	obj = uid982CollectFormReq{}
	err = Query.Bind(req, &obj)
	require.Error(t, err)
	require.ErrorAs(t, err, &fes)
	assert.Len(t, fes, 1)
	assert.Equal(t, "mystery", fes[0].Field)
}

// Compatibility: empty values, defaults and collection formats keep working.
func TestFormBindingCompatibilityEmptyDefaults(t *testing.T) {
	uid982ResetFormStrict(t)

	// Scalar empty value falls back to the default (historical behavior).
	type scalarDefault struct {
		F string `form:"field,default=DefVal"`
	}
	var sd scalarDefault
	err := mapForm(&sd, map[string][]string{"field": {""}})
	require.NoError(t, err)
	assert.Equal(t, "DefVal", sd.F)

	// Absent slice with semicolon-separated default for multi/csv.
	type sliceDefault struct {
		Friends []string `form:"friends,default=Will;Bill"`
		IDs     []int    `form:"ids,default=1;2;3"`
	}
	var sl sliceDefault
	err = mapForm(&sl, map[string][]string{})
	require.NoError(t, err)
	assert.Equal(t, []string{"Will", "Bill"}, sl.Friends)
	assert.Equal(t, []int{1, 2, 3}, sl.IDs)

	// An explicit empty array-style parameter keeps the historical result
	// (one empty string element for a []string field).
	type emptySlice struct {
		Items []string `form:"items"`
	}
	var es emptySlice
	err = mapForm(&es, map[string][]string{"items": {""}})
	require.NoError(t, err)
	require.Len(t, es.Items, 1)
	assert.Empty(t, es.Items[0])

	// Empty JSON array binds to an empty non-nil-ish slice without error.
	var js []FooStruct
	req := requestWithBody(http.MethodPost, "/", `[]`)
	require.NoError(t, JSON.Bind(req, &js))
	assert.Empty(t, js)
}

// MapFormWithTag (the public custom-tag entry point) also aggregates.
func TestMapFormWithTagAggregatesErrors(t *testing.T) {
	type tagged struct {
		A int `custom:"a"`
		B int `custom:"b"`
	}
	var s tagged
	err := MapFormWithTag(&s, map[string][]string{"a": {"x"}, "b": {"y"}}, "custom")
	require.Error(t, err)
	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	assert.Len(t, fes, 2)
	assert.Equal(t, "a", fes[0].Field)
	assert.Equal(t, "b", fes[1].Field)
	assert.Equal(t, 0, s.A)
	assert.Equal(t, 0, s.B)
}

// JSON validation already produced all field errors; the binder normalizes
// them into the locatable FieldErrors contract while keeping messages.
func TestJSONValidationErrorsCollected(t *testing.T) {
	type jsonReq struct {
		Name string `json:"name" binding:"required"`
		Age  int    `json:"age" binding:"gte=18"`
	}
	obj := jsonReq{}
	err := JSON.BindBody([]byte(`{"name":"","age":5}`), &obj)
	require.Error(t, err)

	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	require.Len(t, fes, 2)
	assert.Equal(t, FieldErrorValidation, fes[0].Kind)
	assert.Equal(t, "name", fes[0].Field)
	assert.Contains(t, fes[0].Message, "required")
	assert.Equal(t, "age", fes[1].Field)
	assert.Contains(t, fes[1].Message, "gte")

	// Atomicity on validation failure.
	assert.Equal(t, jsonReq{}, obj)

	// Valid payload binds and commits.
	obj = jsonReq{}
	require.NoError(t, JSON.BindBody([]byte(`{"name":"bob","age":20}`), &obj))
	assert.Equal(t, "bob", obj.Name)
	assert.Equal(t, 20, obj.Age)
}

// Strict JSON collects every unknown key, including nested paths.
func TestStrictJSONCollectsAllUnknownFields(t *testing.T) {
	type nested struct {
		Bar string `json:"bar"`
	}
	type jsonReq struct {
		Foo    string `json:"foo"`
		Nested nested `json:"nested"`
	}

	// Multiple top-level unknown keys via the per-request binder.
	obj := jsonReq{}
	err := StrictJSON.BindBody([]byte(`{"foo":"ok","extra1":1,"extra2":2}`), &obj)
	require.Error(t, err)
	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	var keys []string
	for _, fe := range fes {
		assert.Equal(t, FieldErrorUnknownField, fe.Kind)
		keys = append(keys, fe.Key)
	}
	assert.ElementsMatch(t, []string{"extra1", "extra2"}, keys)
	assert.Equal(t, jsonReq{}, obj)

	// Nested unknown key is located with its path.
	obj = jsonReq{}
	err = StrictJSON.BindBody([]byte(`{"foo":"ok","nested":{"bar":"b","what":"x"}}`), &obj)
	require.Error(t, err)
	require.ErrorAs(t, err, &fes)
	require.Len(t, fes, 1)
	assert.Equal(t, "nested.what", fes[0].Field)
	assert.Equal(t, "what", fes[0].Key)
	assert.Contains(t, fes[0].Error(), "what")

	// The process-wide flag gets the same aggregation behavior.
	old := EnableDecoderDisallowUnknownFields
	EnableDecoderDisallowUnknownFields = true
	t.Cleanup(func() { EnableDecoderDisallowUnknownFields = old })

	obj = jsonReq{}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"foo":"ok","zebra":1}`))
	err = JSON.Bind(req, &obj)
	require.Error(t, err)
	require.ErrorAs(t, err, &fes)
	require.Len(t, fes, 1)
	assert.Equal(t, "zebra", fes[0].Field)
}

// Strict JSON preserves the historical first-error behavior for transport
// and empty-body problems (errors.Is to io.EOF).
func TestStrictJSONPreservesRawDecodeErrors(t *testing.T) {
	type jsonReq struct {
		Foo string `json:"foo"`
	}

	err := StrictJSON.BindBody([]byte(``), &jsonReq{})
	require.Error(t, err)
	require.ErrorIs(t, err, io.EOF)

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"foo":`))
	err = StrictJSON.Bind(req, &jsonReq{})
	require.Error(t, err)
	// Malformed JSON is a syntax error, not a field aggregate.
	var fes FieldErrors
	assert.NotErrorAs(t, err, &fes)

	require.Error(t, StrictJSON.Bind(nil, &jsonReq{}))
}

// FieldErrors serialize as a structured JSON array for handlers that render
// the error collection directly.
func TestFieldErrorsJSONMarshal(t *testing.T) {
	fes := FieldErrors{
		&FieldError{Field: "age", Key: "age", Kind: FieldErrorInvalidValue, Message: `parsing "bad": invalid syntax`},
		&FieldError{Field: "extra", Key: "extra", Kind: FieldErrorUnknownField, Message: `unknown field "extra"`},
	}
	data, err := json.Marshal(fes)
	require.NoError(t, err)

	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Len(t, decoded, 2)
	assert.Equal(t, "age", decoded[0]["field"])
	assert.Equal(t, "invalid_value", decoded[0]["kind"])
	assert.Equal(t, "extra", decoded[1]["field"])
	_, hasErr := decoded[0]["Err"]
	assert.False(t, hasErr, "underlying error must not be serialized")

	// Empty collection renders as an empty array and has an empty message.
	assert.Empty(t, FieldErrors(nil).Error())
}

// The structured aggregate remains usable with errors.Is/As against wrapped
// underlying errors such as *strconv.NumError.
func TestFieldErrorsUnwrapChain(t *testing.T) {
	uid982ResetFormStrict(t)
	req := uid982FormRequest(t, "/?age=not-an-int", "", MIMEPOSTForm)
	obj := struct {
		Age int `form:"age"`
	}{}
	err := Form.Bind(req, &obj)
	require.Error(t, err)

	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	require.Len(t, fes, 1)

	var numErr *strconv.NumError
	require.ErrorAs(t, err, &numErr)
	assert.Equal(t, "ParseInt", numErr.Func)
}
