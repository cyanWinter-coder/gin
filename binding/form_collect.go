// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package binding

import (
	"net/http"
	"reflect"
	"strings"
)

// EnableFormDisallowUnknownFields controls whether form/query/multipart
// binding rejects request keys that do not match any exported, tag-mapped
// field of the destination struct.
//
// It defaults to false, which keeps the historical behavior of silently
// ignoring unknown form and query parameters. Set it to true (or use the
// per-request StrictForm binder / gin.EnableFormDisallowUnknownFields) to
// collect unknown-field errors instead.
var EnableFormDisallowUnknownFields = false

// fieldCollector accumulates every locatable error encountered while walking
// a destination struct during mapping.
type fieldCollector struct {
	errs []*FieldError
	// path holds the resolved tag keys from the root struct to the field
	// currently being processed. Anonymous embedded fields are promoted and
	// therefore do not add a path segment.
	path []string
}

func newFieldCollector() *fieldCollector {
	return &fieldCollector{}
}

func (c *fieldCollector) push(key string) {
	if key != "" {
		c.path = append(c.path, key)
	}
}

func (c *fieldCollector) pop(key string) {
	if key == "" || len(c.path) == 0 {
		return
	}
	c.path = c.path[:len(c.path)-1]
}

func (c *fieldCollector) location() string {
	return strings.Join(c.path, ".")
}

func (c *fieldCollector) record(field reflect.StructField, tag string, err error) {
	if err == nil {
		return
	}
	key := effectiveTagKey(field, tag)
	loc := c.location()
	if loc == "" {
		loc = key
	}
	c.errs = append(c.errs, newFieldError(loc, key, FieldErrorInvalidValue, err))
}

func (c *fieldCollector) fieldErrors() FieldErrors {
	return FieldErrors(c.errs)
}

// result preserves the error shape of the legacy, fail-fast mapping entry
// points: no problem -> nil; exactly one problem -> the original error
// (keeping sentinel identity and exact messages); several problems ->
// FieldErrors with all locatable entries.
func (c *fieldCollector) result() error {
	switch len(c.errs) {
	case 0:
		return nil
	case 1:
		if c.errs[0].Err != nil {
			return c.errs[0].Err
		}
		return c.errs[0]
	default:
		return c.fieldErrors()
	}
}

// mappingCollect walks value exactly like mapping but keeps going after a
// field error and records every problem in c. It returns whether any value
// was set, mirroring mapping's boolean result.
func mappingCollect(value reflect.Value, field reflect.StructField, setter setter, tag string, c *fieldCollector) bool {
	if field.Tag.Get(tag) == "-" { // just ignoring this field
		return false
	}

	vKind := value.Kind()

	if vKind == reflect.Ptr {
		var isNew bool
		vPtr := value
		if value.IsNil() {
			isNew = true
			vPtr = reflect.New(value.Type().Elem())
		}
		isSet := mappingCollect(vPtr.Elem(), field, setter, tag, c)
		if isNew && isSet {
			value.Set(vPtr)
		}
		return isSet
	}

	if vKind != reflect.Struct || !field.Anonymous {
		if ok, err := tryToSetValue(value, field, setter, tag); err != nil {
			c.record(field, tag, err)
		} else if ok {
			return true
		}
	}

	if vKind == reflect.Struct {
		tValue := value.Type()

		var isSet bool
		for i := range value.NumField() {
			sf := tValue.Field(i)
			if sf.PkgPath != "" && !sf.Anonymous { // unexported
				continue
			}

			key := effectiveTagKey(sf, tag)
			// Anonymous embedded fields are promoted: their children keep
			// their own tag keys and must not be prefixed with the embed name.
			promoted := sf.Anonymous && sf.Tag.Get(tag) == ""
			if !promoted {
				c.push(key)
			}
			ok := mappingCollect(value.Field(i), sf, setter, tag, c)
			if !promoted {
				c.pop(key)
			}
			isSet = isSet || ok
		}
		return isSet
	}
	return false
}

// acceptedTagKeys returns every request key that the mapping walk can read
// for typ under tag. It mirrors mappingCollect's field resolution, including
// promoted anonymous embedded fields and recursively walked struct fields.
func acceptedTagKeys(typ reflect.Type, tag string) map[string]struct{} {
	keys := make(map[string]struct{})
	collectAcceptedTagKeys(typ, tag, keys)
	return keys
}

func collectAcceptedTagKeys(typ reflect.Type, tag string, keys map[string]struct{}) {
	for typ != nil && typ.Kind() == reflect.Ptr {
		typ = typ.Elem()
	}
	if typ == nil || typ.Kind() != reflect.Struct {
		return
	}

	for i := range typ.NumField() {
		sf := typ.Field(i)
		if sf.PkgPath != "" && !sf.Anonymous {
			continue
		}

		tv := sf.Tag.Get(tag)
		name := tagName(sf, tag)
		if name == "-" {
			continue
		}

		if sf.Anonymous && tv == "" {
			// Promote the embedded field's keys.
			collectAcceptedTagKeys(sf.Type, tag, keys)
			continue
		}

		if name == "" {
			name = sf.Name
		}
		keys[name] = struct{}{}

		// The walker also descends into struct/slice/array fields and reads
		// their children's keys directly, so register those too.
		ft := sf.Type
		for ft != nil && ft.Kind() == reflect.Ptr {
			ft = ft.Elem()
		}
		switch ft.Kind() {
		case reflect.Struct:
			collectAcceptedTagKeys(ft, tag, keys)
		case reflect.Slice, reflect.Array:
			et := ft.Elem()
			for et != nil && et.Kind() == reflect.Ptr {
				et = et.Elem()
			}
			if et != nil && et.Kind() == reflect.Struct {
				collectAcceptedTagKeys(et, tag, keys)
			}
		}
	}
}

// scanUnknownFormKeys reports source keys that no destination field reads.
// The source is a flat key->values map (form/query parameters are flat).
func scanUnknownFormKeys(typ reflect.Type, source map[string][]string, tag string) FieldErrors {
	accepted := acceptedTagKeys(typ, tag)
	var errs FieldErrors
	for key := range source {
		if _, ok := accepted[key]; ok {
			continue
		}
		errs = append(errs, unknownFieldError(key, key, ""))
	}
	return errs
}

// bindFormValues binds a flat form/query source into obj. It collects all
// conversion errors and, when strictUnknown is set, all unknown-key errors
// in one pass. The destination is only mutated on success via bindAtomic.
func bindFormValues(obj any, source map[string][]string, strictUnknown bool) error {
	return bindAtomic(obj, func(dst any) error {
		dstVal := reflect.ValueOf(dst)
		if dstVal.Kind() == reflect.Ptr {
			dstVal = dstVal.Elem()
		}

		// map[string]... destinations keep the dedicated map-copy path.
		if dstVal.Kind() == reflect.Map && dstVal.Type().Key().Kind() == reflect.String {
			if err := mapForm(dst, source); err != nil {
				return err
			}
			return validateDestination(dst, "form")
		}

		c := newFieldCollector()
		mappingCollect(dstVal, emptyField, formSource(source), "form", c)
		errs := c.fieldErrors()
		if strictUnknown {
			errs = append(errs, scanUnknownFormKeys(dstVal.Type(), source, "form")...)
		}
		if len(errs) > 0 {
			return errs
		}
		return validateDestination(dst, "form")
	})
}

// bindMultipartValues binds a multipart request (values and files) into obj
// using the multipart setter.
func bindMultipartValues(obj any, req *http.Request, strictUnknown bool) error {
	return bindAtomic(obj, func(dst any) error {
		src := (*multipartRequest)(req)
		dstVal := reflect.ValueOf(dst).Elem()

		c := newFieldCollector()
		mappingCollect(dstVal, emptyField, src, "form", c)
		errs := c.fieldErrors()

		if strictUnknown && req.MultipartForm != nil {
			keys := make(map[string][]string, len(req.MultipartForm.Value)+len(req.MultipartForm.File))
			for k, v := range req.MultipartForm.Value {
				keys[k] = v
			}
			for k := range req.MultipartForm.File {
				keys[k] = nil
			}
			errs = append(errs, scanUnknownFormKeys(dstVal.Type(), keys, "form")...)
		}

		if len(errs) > 0 {
			return errs
		}
		return validateDestination(dst, "form")
	})
}
