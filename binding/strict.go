// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package binding

import (
	"net/http"
	"reflect"
)

// EnableFormDisallowUnknownFields controls whether form/query/multipart
// binding rejects request keys that do not match any exported, tag-mapped
// field of the destination struct.
//
// It defaults to false, which keeps the historical behavior of silently
// ignoring unknown form and query parameters. Set it to true (or use the
// per-request StrictForm binder / gin.EnableFormDisallowUnknownFields) to
// collect unknown-field errors together with conversion and validation
// errors. The atomic multi-source binder (Multi/BindMulti) always reports
// unknown keys regardless of this flag.
var EnableFormDisallowUnknownFields = false

// StrictJSON is a JSON Binding that always rejects unknown fields and
// collects every locatable problem as FieldErrors. It is the per-request
// counterpart of the process-wide EnableDecoderDisallowUnknownFields switch.
type strictJSONMultiBinder struct{}

// Name implements Binding.
func (strictJSONMultiBinder) Name() string { return "strict-json" }

// Bind implements Binding.
func (strictJSONMultiBinder) Bind(req *http.Request, obj any) error {
	return BindMulti(req, obj,
		WithMultiSources(SourceJSON),
		WithDetectDuplicateJSONKeys(false))
}

// StrictForm is a form/query/multipart Binding that always rejects keys
// unknown to the destination struct and collects every locatable problem as
// FieldErrors, independently of EnableFormDisallowUnknownFields.
type strictFormMultiBinder struct{}

// Name implements Binding.
func (strictFormMultiBinder) Name() string { return "strict-form" }

// Bind implements Binding.
func (strictFormMultiBinder) Bind(req *http.Request, obj any) error {
	return BindMulti(req, obj,
		WithMultiSources(SourceQuery|SourceForm),
		WithDetectDuplicateJSONKeys(false))
}

var (
	// StrictJSON is the strict JSON binding engine.
	StrictJSON Binding = strictJSONMultiBinder{}
	// StrictForm is the strict form/query/multipart binding engine.
	StrictForm Binding = strictFormMultiBinder{}
)

// collectorResult preserves the legacy fail-fast entry-point contract for
// the flag-driven strict paths: no problem -> nil; exactly one problem ->
// the original underlying error (keeping sentinel identity and exact
// messages); several problems -> FieldErrors with all locatable entries.
func collectorResult(errs FieldErrors) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		if errs[0] != nil && errs[0].Err != nil {
			return errs[0].Err
		}
		return errs[0]
	default:
		return errs
	}
}

// bindFlatFormStrict atomically binds a flat key->values source (query or
// urlencoded form) while collecting conversion and unknown-key errors.
func bindFlatFormStrict(obj any, source map[string][]string, tag string) error {
	return commitAtomic(obj, func(dst any) error {
		dstVal := reflect.ValueOf(dst).Elem()

		// map[string]... destinations keep the dedicated map-copy path.
		if dstVal.Kind() == reflect.Map && dstVal.Type().Key().Kind() == reflect.String {
			if err := mapFormByTag(dst, source, tag); err != nil {
				return err
			}
			return validateAtomic(dst)
		}

		c := newMultiFieldCollector()
		mappingCollectMulti(dstVal, emptyField, formSource(source), tag, c)
		errs := c.errs
		errs = append(errs, scanUnknownFlatKeys(dstVal.Type(), source, tag, false, nil)...)
		if len(errs) > 0 {
			return collectorResult(errs)
		}
		return validateAtomic(dst)
	})
}

// bindMultipartFormStrict atomically binds a multipart request (values and
// files) while collecting conversion and unknown-key errors.
func bindMultipartFormStrict(obj any, req *http.Request) error {
	return commitAtomic(obj, func(dst any) error {
		dstVal := reflect.ValueOf(dst).Elem()
		c := newMultiFieldCollector()
		mappingCollectMulti(dstVal, emptyField, (*multipartRequest)(req), "form", c)

		if req.MultipartForm != nil {
			keys := make(map[string][]string, len(req.MultipartForm.Value)+len(req.MultipartForm.File))
			for k, v := range req.MultipartForm.Value {
				keys[k] = v
			}
			for k := range req.MultipartForm.File {
				keys[k] = nil
			}
			c.errs = append(c.errs, scanUnknownFlatKeys(dstVal.Type(), keys, "form", false, nil)...)
		}

		if len(c.errs) > 0 {
			return collectorResult(c.errs)
		}
		return validateAtomic(dst)
	})
}
