// Copyright 2014 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package binding

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin/codec/json"
)

// EnableDecoderUseNumber is used to call the UseNumber method on the JSON
// Decoder instance. UseNumber causes the Decoder to unmarshal a number into an
// any as a Number instead of as a float64.
var EnableDecoderUseNumber = false

// EnableDecoderDisallowUnknownFields is used to call the DisallowUnknownFields method
// on the JSON Decoder instance. DisallowUnknownFields causes the Decoder to
// return an error when the destination is a struct and the input contains object
// keys which do not match any non-ignored, exported fields in the destination.
//
// When enabled, all unknown keys found in the payload are collected and
// returned together as FieldErrors instead of stopping at the first one.
var EnableDecoderDisallowUnknownFields = false

type jsonBinding struct{}

func (jsonBinding) Name() string {
	return "json"
}

func (jsonBinding) Bind(req *http.Request, obj any) error {
	if req == nil || req.Body == nil {
		return errors.New("invalid request")
	}
	return bindJSONRequest(req.Body, obj, EnableDecoderDisallowUnknownFields)
}

func (jsonBinding) BindBody(body []byte, obj any) error {
	return bindJSONBytes(body, obj, EnableDecoderDisallowUnknownFields)
}

// strictJSONBinding is a JSON binding which always rejects unknown fields,
// regardless of the value of EnableDecoderDisallowUnknownFields. All
// locatable field errors are collected and returned together as FieldErrors.
type strictJSONBinding struct{}

func (strictJSONBinding) Name() string {
	return "strict-json"
}

func (strictJSONBinding) Bind(req *http.Request, obj any) error {
	if req == nil || req.Body == nil {
		return errors.New("invalid request")
	}
	return bindJSONRequest(req.Body, obj, true)
}

func (strictJSONBinding) BindBody(body []byte, obj any) error {
	return bindJSONBytes(body, obj, true)
}

// bindJSONRequest binds a streaming request body. Strict unknown-field
// handling buffers the body so every unknown key can be enumerated after the
// streaming decoder reports the first one.
func bindJSONRequest(r io.Reader, obj any, strict bool) error {
	effectiveStrict := strict || EnableDecoderDisallowUnknownFields
	if !effectiveStrict {
		return bindAtomic(obj, func(dst any) error {
			return decodeJSON(r, dst, false, nil)
		})
	}

	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	return bindJSONBytes(data, obj, strict)
}

func bindJSONBytes(data []byte, obj any, strict bool) error {
	effectiveStrict := strict || EnableDecoderDisallowUnknownFields
	return bindAtomic(obj, func(dst any) error {
		return decodeJSON(bytes.NewReader(data), dst, effectiveStrict, data)
	})
}

func decodeJSON(r io.Reader, obj any, strict bool, raw []byte) error {
	decoder := json.API.NewDecoder(r)
	if EnableDecoderUseNumber {
		decoder.UseNumber()
	}
	if strict {
		decoder.DisallowUnknownFields()
	}
	if err := decoder.Decode(obj); err != nil {
		// The streaming decoder stops at the first unknown field. In strict
		// mode, re-scan the buffered payload to report every unknown key.
		if strict && raw != nil && isUnknownFieldDecodeError(err) {
			if fes := collectJSONUnknownFields(raw, obj); len(fes) > 0 {
				return fes
			}
		}
		return err
	}
	return validateDestination(obj, "json")
}

// isUnknownFieldDecodeError reports whether a decoder error is the
// "unknown field" rejection produced by DisallowUnknownFields. The check is
// message-based so it works with the configurable JSON codecs as well.
func isUnknownFieldDecodeError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "unknown field")
}
