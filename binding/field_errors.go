// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package binding

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/go-playground/validator/v10"
)

// Field error kinds classify the source of a FieldError.
const (
	// FieldErrorUnknownField is reported for request keys that do not match
	// any field of the destination struct when strict unknown-field handling
	// is enabled.
	FieldErrorUnknownField = "unknown_field"

	// FieldErrorInvalidValue is reported when a request value cannot be
	// converted or assigned to the target field.
	FieldErrorInvalidValue = "invalid_value"

	// FieldErrorValidation is reported by the StructValidator for a field
	// that failed a binding rule (for example "required" or "gte").
	FieldErrorValidation = "validation"
)

// FieldError is a single, locatable problem encountered while binding a
// request. A binding pass can return several FieldError values at once via
// FieldErrors instead of stopping at the first problem.
type FieldError struct {
	// Field is the dotted path of the destination field that failed, using
	// the binding tag keys (for example "user.age" or "items[0].name").
	// It falls back to the Go struct field path when the tag cannot be
	// resolved.
	Field string `json:"field"`

	// Key is the raw request key (form/query/JSON object key) that produced
	// the error, when it is known.
	Key string `json:"key,omitempty"`

	// Kind is one of the FieldError* constants.
	Kind string `json:"kind,omitempty"`

	// Message is a human-readable description of the problem. It always
	// contains the text of the underlying error so existing error-message
	// matching keeps working.
	Message string `json:"message"`

	// Err is the underlying error, if any. It is not serialized to JSON.
	Err error `json:"-"`
}

// Error implements the error interface. The field locator is prefixed when
// available so the returned string stays self-describing in logs and in
// responses that only render err.Error().
func (e *FieldError) Error() string {
	if e == nil {
		return ""
	}
	msg := e.Message
	if msg == "" && e.Err != nil {
		msg = e.Err.Error()
	}
	if e.Field != "" {
		return e.Field + ": " + msg
	}
	return msg
}

// Unwrap returns the underlying error so errors.Is and errors.As keep
// working (for example against *strconv.NumError or validator errors).
func (e *FieldError) Unwrap() error {
	return e.Err
}

// FieldErrors is an ordered collection of locatable field errors collected
// during a single binding pass. It implements error and can be inspected
// programmatically with errors.As or serialized as a JSON array.
type FieldErrors []*FieldError

var _ error = FieldErrors(nil)

// Error concatenates all field errors, one per line.
func (es FieldErrors) Error() string {
	if len(es) == 0 {
		return ""
	}
	lines := make([]string, 0, len(es))
	for _, e := range es {
		if e != nil {
			lines = append(lines, e.Error())
		}
	}
	return strings.Join(lines, "\n")
}

// Unwrap exposes every contained error to errors.Is and errors.As.
func (es FieldErrors) Unwrap() []error {
	out := make([]error, len(es))
	for i, e := range es {
		out[i] = e
	}
	return out
}

// Fields returns the distinct field locators in encounter order.
func (es FieldErrors) Fields() []string {
	seen := make(map[string]struct{}, len(es))
	fields := make([]string, 0, len(es))
	for _, e := range es {
		if e == nil || e.Field == "" {
			continue
		}
		if _, ok := seen[e.Field]; ok {
			continue
		}
		seen[e.Field] = struct{}{}
		fields = append(fields, e.Field)
	}
	return fields
}

// AsFieldErrors reports whether err contains a FieldErrors collection and
// returns it. It follows the error chain, including wrapped aggregates.
func AsFieldErrors(err error) (FieldErrors, bool) {
	var es FieldErrors
	if errors.As(err, &es) {
		return es, true
	}
	return nil, false
}

// newFieldError builds a FieldError, defaulting the message to the underlying
// error text.
func newFieldError(field, key, kind string, err error) *FieldError {
	fe := &FieldError{Field: field, Key: key, Kind: kind, Err: err}
	if err != nil {
		fe.Message = err.Error()
	}
	return fe
}

// bindAtomic runs bind against a detached working value of the same type as
// the destination pointed to by obj. The working value is committed to obj
// only when bind succeeds, so a failed binding never leaves the caller's
// destination partially updated.
//
// For struct destinations the working value starts as a shallow copy of the
// current destination: this keeps the per-call atomicity guarantee while
// allowing the common mixed-source pattern of binding query/form values
// first and a JSON body into the same struct afterwards (each successful
// call commits its merged result). Map and slice destinations start empty
// because the binders replace or fill them wholesale.
func bindAtomic(obj any, bind func(dst any) error) error {
	rv := reflect.ValueOf(obj)
	if rv.Kind() != reflect.Ptr || rv.IsNil() {
		// Non-pointer or nil destination: preserve the historical behavior
		// of handing the value straight to the binder.
		return bind(obj)
	}

	elem := rv.Elem()
	shadow := reflect.New(elem.Type())
	switch elem.Kind() {
	case reflect.Struct:
		shadow.Elem().Set(elem)
	case reflect.Map:
		// A fresh map ensures a failed map copy cannot mutate the caller's
		// map; the filled map header is committed on success.
		shadow.Elem().Set(reflect.MakeMap(elem.Type()))
	}

	if err := bind(shadow.Interface()); err != nil {
		return err
	}
	elem.Set(shadow.Elem())
	return nil
}

// validateDestination runs the configured validator and normalizes the
// default validator's field errors into a FieldErrors collection.
//
// Infrastructure errors and validators returning other error types (for
// example Gin's SliceValidationError for a top-level slice) are returned
// unchanged to preserve their existing contracts.
func validateDestination(dst any, tag string) error {
	if Validator == nil {
		return nil
	}
	err := Validator.ValidateStruct(dst)
	if err == nil {
		return nil
	}
	if fes := validatorFieldErrors(dst, tag, err); len(fes) > 0 {
		return fes
	}
	return err
}

// validatorFieldErrors converts a validator.ValidationErrors value into
// locatable FieldError entries. It returns nil when err is not a default
// validator field-error collection.
func validatorFieldErrors(dst any, tag string, err error) FieldErrors {
	var verrs validator.ValidationErrors
	if !errors.As(err, &verrs) {
		return nil
	}

	var typ reflect.Type
	if rv := reflect.ValueOf(dst); rv.IsValid() {
		typ = rv.Type()
		for typ != nil && typ.Kind() == reflect.Ptr {
			typ = typ.Elem()
		}
	}

	out := make(FieldErrors, 0, len(verrs))
	for _, ve := range verrs {
		field, key := validatorLocator(typ, ve, tag)
		out = append(out, &FieldError{
			Field:   field,
			Key:     key,
			Kind:    FieldErrorValidation,
			Message: ve.Error(),
			Err:     ve,
		})
	}
	return out
}

// validatorLocator maps a validator namespace (Go field path, possibly with
// slice indices) to the dotted tag-key path used by the request. It is
// best-effort and falls back to the validator namespace.
func validatorLocator(t reflect.Type, ve validator.FieldError, tag string) (field, key string) {
	namespace := ve.Namespace()
	if t == nil {
		return namespace, ve.Field()
	}

	segments := splitNamespace(namespace)
	if len(segments) == 0 {
		return namespace, ve.Field()
	}

	cur := t
	// The first namespace segment is the top-level struct type name.
	if cur.Name() != "" && segments[0].name == cur.Name() {
		segments = segments[1:]
	}

	path := make([]string, 0, len(segments))
	leafKey := ve.Field()
	for _, seg := range segments {
		for cur != nil && cur.Kind() == reflect.Ptr {
			cur = cur.Elem()
		}
		if cur == nil || cur.Kind() != reflect.Struct {
			break
		}
		sf, ok := cur.FieldByName(seg.name)
		if !ok {
			break
		}
		name := tagName(sf, tag)
		if name == "" {
			name = sf.Name
		}
		path = append(path, name)
		leafKey = name

		cur = sf.Type
		if seg.index != "" {
			for cur != nil && cur.Kind() == reflect.Ptr {
				cur = cur.Elem()
			}
			if cur != nil && (cur.Kind() == reflect.Slice || cur.Kind() == reflect.Array) {
				cur = cur.Elem()
				for cur != nil && cur.Kind() == reflect.Ptr {
					cur = cur.Elem()
				}
			}
		}
	}

	if len(path) == 0 {
		return namespace, ve.Field()
	}
	return strings.Join(path, "."), leafKey
}

type namespaceSegment struct {
	name  string
	index string
}

// splitNamespace splits a validator namespace such as
// "Req.Items[0].Name" into [{Req, ""} {Items, "0"} {Name, ""}].
func splitNamespace(ns string) []namespaceSegment {
	if ns == "" {
		return nil
	}
	raw := strings.Split(ns, ".")
	segs := make([]namespaceSegment, 0, len(raw))
	for _, part := range raw {
		name := part
		index := ""
		if open := strings.IndexByte(part, '['); open >= 0 {
			name = part[:open]
			if closeOff := strings.IndexByte(part[open:], ']'); closeOff > 0 {
				index = part[open+1 : open+closeOff]
			}
		}
		if name != "" {
			segs = append(segs, namespaceSegment{name: name, index: index})
		}
	}
	return segs
}

// tagName returns the first name component of a struct field tag for the
// given tag key (for example "form" from `form:"age,default=1"`). It
// returns "" when the tag is absent or explicitly "-".
func tagName(sf reflect.StructField, tag string) string {
	tv := sf.Tag.Get(tag)
	if tv == "" {
		return ""
	}
	name, _ := head(tv, ",")
	if name == "-" {
		return ""
	}
	return name
}

// effectiveTagKey returns the request key the mapping walk resolves for a
// field: the tag's name component when present, otherwise the Go field
// name (see tryToSetValue).
func effectiveTagKey(sf reflect.StructField, tag string) string {
	if name := tagName(sf, tag); name != "" {
		return name
	}
	return sf.Name
}

// unknownFieldError builds a FieldError for an unrecognized request key.
func unknownFieldError(path, key, codecPrefix string) *FieldError {
	return &FieldError{
		Field:   path,
		Key:     key,
		Kind:    FieldErrorUnknownField,
		Message: fmt.Sprintf("%sunknown field %q", codecPrefix, key),
	}
}
