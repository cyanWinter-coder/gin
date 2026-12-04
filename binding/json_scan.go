// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package binding

import (
	"bytes"
	stdjson "encoding/json"
	"reflect"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin/codec/json"
)

var jsonUnmarshalerType = reflect.TypeOf((*stdjson.Unmarshaler)(nil)).Elem()

// scanDuplicateJSONKeys walks a raw JSON payload with the streaming token
// API and records one FieldError per repeated object key. Unlike a plain
// unmarshal (which silently keeps the last value), this makes ambiguous
// payloads diagnosable. The walk is codec-independent and never allocates
// the decoded destination.
func scanDuplicateJSONKeys(data []byte) FieldErrors {
	dec := stdjson.NewDecoder(bytes.NewReader(data))
	var errs FieldErrors

	type frame struct {
		isObject  bool
		path      string // path of this container
		seen      map[string]struct{}
		nextKey   string // object: key whose value follows
		expectKey bool   // object: the next string token is a key
		index     int    // array: next element index
	}

	var stack []*frame

	childPath := func(parent *frame) string {
		if parent == nil {
			return ""
		}
		if parent.isObject {
			if parent.path == "" {
				return parent.nextKey
			}
			return parent.path + "." + parent.nextKey
		}
		return parent.path + "[" + strconv.Itoa(parent.index) + "]"
	}

	consumeValue := func(f *frame) {
		if f == nil {
			return
		}
		if f.isObject {
			f.expectKey = true
		} else {
			f.index++
		}
	}

	for {
		tok, err := dec.Token()
		if err != nil {
			// io.EOF is the normal end; any other error means the payload is
			// invalid JSON and the main decode reports the syntax problem.
			break
		}

		switch t := tok.(type) {
		case stdjson.Delim:
			switch t {
			case '{':
				var parent *frame
				if n := len(stack); n > 0 {
					parent = stack[n-1]
				}
				stack = append(stack, &frame{
					isObject:  true,
					path:      childPath(parent),
					seen:      make(map[string]struct{}),
					expectKey: true,
				})
			case '[':
				var parent *frame
				if n := len(stack); n > 0 {
					parent = stack[n-1]
				}
				stack = append(stack, &frame{
					isObject: false,
					path:     childPath(parent),
				})
			case '}', ']':
				if n := len(stack); n > 0 {
					stack = stack[:n-1]
				}
				if n := len(stack); n > 0 {
					consumeValue(stack[n-1])
				}
			}
		case string:
			if n := len(stack); n > 0 {
				f := stack[n-1]
				if f.isObject && f.expectKey {
					key := t
					if _, dup := f.seen[key]; dup {
						loc := f.path
						if loc == "" {
							loc = key
						} else {
							loc = loc + "." + key
						}
						errs = append(errs, duplicateKeyError(loc, key))
					}
					f.seen[key] = struct{}{}
					f.nextKey = key
					f.expectKey = false
				} else {
					consumeValue(f)
				}
			}
		default:
			if n := len(stack); n > 0 {
				consumeValue(stack[n-1])
			}
		}
	}

	return errs
}

// collectJSONUnknownFields scans a JSON payload against the destination type
// and returns one FieldError per object key that no field of the type (or of
// its nested structs) accepts.
//
// The matching follows the common encoding/json rules: the json tag name (or
// the Go field name), case-insensitive matching, and promotion of anonymous
// embedded fields. Map, interface and json.RawMessage fields accept arbitrary
// keys and therefore stop the walk.
func collectJSONUnknownFields(data []byte, dst any) FieldErrors {
	var root any
	if err := json.API.Unmarshal(data, &root); err != nil {
		// The payload is not a valid JSON value; return no collected fields
		// so the caller surfaces the original decoder error instead.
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
	walkJSONUnknownMulti(root, t, "", &errs)
	return errs
}

func walkJSONUnknownMulti(node any, t reflect.Type, path string, errs *FieldErrors) {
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

		fields := jsonFieldIndexMulti(t)
		for key, val := range obj {
			childPath := joinJSONPathMulti(path, key)
			sf, known := matchJSONFieldMulti(fields, key)
			if !known {
				*errs = append(*errs, unknownFieldError(childPath, key, "json: "))
				continue
			}
			walkJSONUnknownMulti(val, sf.Type, childPath, errs)
		}

	case reflect.Slice, reflect.Array:
		arr, ok := node.([]any)
		if !ok {
			return
		}
		elemType := t.Elem()
		for i, val := range arr {
			childPath := path + "[" + strconv.Itoa(i) + "]"
			walkJSONUnknownMulti(val, elemType, childPath, errs)
		}

	case reflect.Map, reflect.Interface:
		// Arbitrary keys/values are accepted.
		return

	default:
		return
	}
}

// jsonFieldIndexMulti maps the case-folded accepted JSON key to the struct
// field that receives it for a struct type, including promoted anonymous
// fields.
func jsonFieldIndexMulti(t reflect.Type) map[string]reflect.StructField {
	index := make(map[string]reflect.StructField)
	collectJSONFieldsMulti(t, index)
	return index
}

func collectJSONFieldsMulti(t reflect.Type, index map[string]reflect.StructField) {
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
				collectJSONFieldsMulti(sf.Type, index)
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

func matchJSONFieldMulti(index map[string]reflect.StructField, key string) (reflect.StructField, bool) {
	if sf, ok := index[strings.ToLower(key)]; ok {
		return sf, true
	}
	return reflect.StructField{}, false
}

func joinJSONPathMulti(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}
