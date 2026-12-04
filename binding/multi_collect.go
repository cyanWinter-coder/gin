// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package binding

import (
	"reflect"
	"strings"
)

// multiFieldCollector accumulates every locatable error encountered while
// walking a destination struct during one source mapping pass.
type multiFieldCollector struct {
	errs []*FieldError
	// path holds the resolved tag keys from the root struct to the field
	// currently being processed. Anonymous embedded fields are promoted and
	// therefore do not add a path segment.
	path []string
}

func newMultiFieldCollector() *multiFieldCollector {
	return &multiFieldCollector{}
}

func (c *multiFieldCollector) push(key string) {
	if key != "" {
		c.path = append(c.path, key)
	}
}

func (c *multiFieldCollector) pop(key string) {
	if key == "" || len(c.path) == 0 {
		return
	}
	c.path = c.path[:len(c.path)-1]
}

func (c *multiFieldCollector) location() string {
	return strings.Join(c.path, ".")
}

func (c *multiFieldCollector) record(field reflect.StructField, tag string, err error) {
	if err == nil {
		return
	}
	key := resolvedTagKey(field, tag)
	loc := c.location()
	if loc == "" {
		loc = key
	}
	c.errs = append(c.errs, newFieldError(loc, key, FieldErrorInvalidValue, err))
}

// mappingCollectMulti walks value exactly like mapping but keeps going after
// a field error and records every problem in c. It returns whether any value
// was set, mirroring mapping's boolean result.
func mappingCollectMulti(value reflect.Value, field reflect.StructField, setter setter, tag string, c *multiFieldCollector) bool {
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
		isSet := mappingCollectMulti(vPtr.Elem(), field, setter, tag, c)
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

			key := resolvedTagKey(sf, tag)
			// Anonymous embedded fields are promoted: their children keep
			// their own tag keys and must not be prefixed with the embed name.
			promoted := sf.Anonymous && sf.Tag.Get(tag) == ""
			if !promoted {
				c.push(key)
			}
			ok := mappingCollectMulti(value.Field(i), sf, setter, tag, c)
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
// for typ under tag. It mirrors mappingCollectMulti's field resolution,
// including promoted anonymous embedded fields and recursively walked struct
// and struct-slice fields (form/query maps are flat).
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
		name := tagKeyFor(sf, tag)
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
		// their children's keys directly from the flat source map, so
		// register those too.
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

// scanUnknownFlatKeys reports source keys that no destination field reads
// for the given tag. source is a flat key->values map (query/form/header).
// When canonicalize is true (HTTP headers), both sides are compared with
// textproto.CanonicalMIMEHeaderKey.
func scanUnknownFlatKeys(typ reflect.Type, source map[string][]string, tag string, canonicalize bool, allow map[string]struct{}) FieldErrors {
	accepted := acceptedTagKeys(typ, tag)
	normalizedAccepted := make(map[string]struct{}, len(accepted))
	for k := range accepted {
		if canonicalize {
			normalizedAccepted[canonicalHeaderKey(k)] = struct{}{}
		} else {
			normalizedAccepted[k] = struct{}{}
		}
	}

	var errs FieldErrors
	for key := range source {
		if key == "" {
			continue
		}
		lookup := key
		if canonicalize {
			lookup = canonicalHeaderKey(key)
		}
		if _, ok := normalizedAccepted[lookup]; ok {
			continue
		}
		if allow != nil {
			if _, ok := allow[lookup]; ok {
				continue
			}
			if _, ok := allow[key]; ok {
				continue
			}
		}
		errs = append(errs, unknownFieldError(key, key, ""))
	}
	return errs
}
