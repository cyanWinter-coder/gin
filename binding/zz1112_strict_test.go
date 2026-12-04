// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package binding

import (
	"errors"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func zz1112ResetFormStrictFlag(t *testing.T) {
	t.Helper()
	old := EnableFormDisallowUnknownFields
	EnableFormDisallowUnknownFields = false
	t.Cleanup(func() { EnableFormDisallowUnknownFields = old })
}

// The per-request StrictJSON binder aggregates unknown fields and stays
// atomic.
func TestZZ1112StrictJSONBinder(t *testing.T) {
	obj := zz1112UnknownReq{}
	req := zz1112NewRequest(t, "/", MIMEJSON, `{"name":"bob","extra":1}`, nil)
	err := StrictJSON.Bind(req, &obj)
	require.Error(t, err)

	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	require.Len(t, fes, 1)
	assert.Equal(t, FieldErrorUnknownField, fes[0].Kind)
	assert.Equal(t, "extra", fes[0].Key)
	assert.Equal(t, zz1112UnknownReq{}, obj)

	ok := zz1112UnknownReq{}
	good := zz1112NewRequest(t, "/", MIMEJSON, `{"name":"ok"}`, nil)
	require.NoError(t, StrictJSON.Bind(good, &ok))
	assert.Equal(t, "ok", ok.Name)
}

// The per-request StrictForm binder reports query and form unknown keys.
func TestZZ1112StrictFormBinder(t *testing.T) {
	obj := zz1112UnknownReq{}
	req := zz1112NewRequest(t, "/?name=a&qextra=1", MIMEPOSTForm,
		"fextra=2&name=b", nil)
	err := StrictForm.Bind(req, &obj)
	require.Error(t, err)

	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	keys := map[string]string{}
	for _, fe := range fes {
		if fe.Kind == FieldErrorUnknownField {
			keys[fe.Key] = fe.Field
		}
	}
	assert.Contains(t, keys, "qextra")
	assert.Contains(t, keys, "fextra")
	assert.Equal(t, zz1112UnknownReq{}, obj)
}

// With the global switch on, the legacy Query binder collects conversion
// and unknown-key errors together while preserving a single raw parse error.
func TestZZ1112GlobalFormStrictFlagWiring(t *testing.T) {
	zz1112ResetFormStrictFlag(t)
	EnableFormDisallowUnknownFields = true

	// Multiple problems -> FieldErrors aggregate.
	obj := zz1112ConvertReq{}
	req := zz1112NewRequest(t, "/?age=bad&bogus=1", "", "", nil)
	err := Query.Bind(req, &obj)
	require.Error(t, err)
	var fes FieldErrors
	require.ErrorAs(t, err, &fes)
	kinds := map[string]int{}
	for _, fe := range fes {
		kinds[fe.Kind]++
	}
	assert.GreaterOrEqual(t, kinds[FieldErrorInvalidValue], 1)
	assert.GreaterOrEqual(t, kinds[FieldErrorUnknownField], 1)
	assert.Equal(t, zz1112ConvertReq{}, obj)

	// A single conversion error keeps the original error identity/message.
	one := zz1112ConvertReq{}
	oneReq := zz1112NewRequest(t, "/?age=bad", "", "", nil)
	err = Query.Bind(oneReq, &one)
	require.Error(t, err)
	var numErr *strconv.NumError
	assert.True(t, errors.As(err, &numErr))
	assert.Contains(t, err.Error(), `parsing "bad"`)
	assert.Equal(t, 0, one.Age)
}

// With the switch off (the default), legacy binders keep ignoring unknown
// keys and use the historical fail-fast mapping.
func TestZZ1112GlobalFormStrictFlagDefaultOff(t *testing.T) {
	zz1112ResetFormStrictFlag(t) // leaves flag false

	obj := zz1112UnknownReq{}
	req := zz1112NewRequest(t, "/?name=a&bogus=2", "", "", nil)
	require.NoError(t, Query.Bind(req, &obj))
	assert.Equal(t, "a", obj.Name)
}
