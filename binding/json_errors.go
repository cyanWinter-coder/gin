// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package binding

import (
	stdjson "encoding/json"
	"reflect"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin/codec/json"
)

var jsonUnmarshalerType = reflect.TypeOf((*stdjson.Unmarshaler)(nil)).Elem()

// collectJSONUnknownFields scans a JSON payload against the destination type
// and returns one FieldError per object key that no field of the type (or of
// its nested structs) accepts. It is used after the streaming decoder stops at
// the first unknown field so that every unknown key is reported in one pass.
//
// The matching follows the common encoding/json rules: the json tag name (or
// the Go field name), case-insensitive matching, and promotion of anonymous
// embedded fields. Map, interface and json.RawMessage fields accept arbitrary
// keys and therefore stop the walk.
func collectJSONUnknownFields(data []byte, dst any) FieldErrors {
	var root any
	if err := json.API.Unmarshal(data, &root); err != nil {
		// The payload is not a valid JSON value; return no collected fields so
		// the caller surfaces the original decoder error instead.
		return FieldErrors{}
	}

	t := reflect.TypeOf(dst)
	if t == nil {
		return nil
	}
	for t != nil && t.Kind() == reflect.Ptr {
		t = t.Elem()
	}

	var errs FieldErrors
	walkJSONUnknown(root, t, "", &errs)
	return errs
}

func walkJSONUnknown(node any, t reflect.Type, path string, errs *FieldErrors) {
	for t != nil && t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t == nil {
		return
	}

	switch t.Kind() {
	case reflect.Struct:
		// A type implementing json.Unmarshaler decodes its own keys.
		if reflect.PtrTo(t).Implements(jsonUnmarshalerType) || t.Implements(jsonUnmarshalerType) {
			return
		}

		obj, ok := node.(map[string]any)
		if !ok {
			return
		}

		fields := jsonFieldIndex(t)
		for key, val := range obj {
			childPath := joinJSONPath(path, key)
			sf, known := matchJSONField(fields, key)
			if !known {
				*errs = append(*errs, unknownFieldError(childPath, key, "json: "))
				continue
			}
			walkJSONUnknown(val, sf.Type, childPath, errs)
		}

	case reflect.Slice, reflect.Array:
		arr, ok := node.([]any)
		if !ok {
			return
		}
		elemType := t.Elem()
		for i, val := range arr {
			childPath := path + "[" + strconv.Itoa(i) + "]"
			walkJSONUnknown(val, elemType, childPath, errs)
		}

	case reflect.Map, reflect.Interface:
		// Arbitrary keys/values are accepted.
		return

	default:
		return
	}
}

// jsonFieldIndex maps the case-folded accepted JSON key to the struct field
// that receives it for a struct type, including promoted anonymous fields.
func jsonFieldIndex(t reflect.Type) map[string]reflect.StructField {
	index := make(map[string]reflect.StructField)
	collectJSONFields(t, index)
	return index
}

func collectJSONFields(t reflect.Type, index map[string]reflect.StructField) {
	for t != nil && t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return
	}

	for i := range t.NumField() {
		sf := t.Field(i)
		if sf.PkgPath != "" && !sf.Anonymous {
			continue
		}

		tagValue := sf.Tag.Get("json")
		name, _ := head(tagValue, ",")
		if name == "-" {
			continue
		}
		if name == "" {
			if sf.Anonymous && tagValue == "" {
				// Promote anonymous embedded fields.
				collectJSONFields(sf.Type, index)
				continue
			}
			name = sf.Name
		}

		key := strings.ToLower(name)
		if _, exists := index[key]; !exists {
			index[key] = sf
		}
	}
}

// matchJSONField resolves a payload key against the folded field index,
// replicating encoding/json's case-insensitive matching.
func matchJSONField(index map[string]reflect.StructField, key string) (reflect.StructField, bool) {
	if sf, ok := index[strings.ToLower(key)]; ok {
		return sf, true
	}
	return reflect.StructField{}, false
}

func joinJSONPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}
