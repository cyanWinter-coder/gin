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
	// FieldErrorUnknownField is reported for request keys that no field of
	// the destination struct accepts.
	FieldErrorUnknownField = "unknown_field"

	// FieldErrorInvalidValue is reported when a request value cannot be
	// converted or assigned to the target field.
	FieldErrorInvalidValue = "invalid_value"

	// FieldErrorValidation is reported by the StructValidator for a field
	// that failed a binding rule (for example "required" or "gte").
	FieldErrorValidation = "validation"

	// FieldErrorDuplicateKey is reported when a JSON object contains the
	// same key more than once. Encoding a payload with duplicate keys is
	// ambiguous (decoders silently keep the last value), so the atomic
	// multi-source binder rejects it with a locatable diagnostic.
	FieldErrorDuplicateKey = "duplicate_key"

	// FieldErrorCanceled is reported when binding is aborted because the
	// request context was canceled (for example the client disconnected).
	FieldErrorCanceled = "canceled"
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

	// Key is the raw request key (query/form/header/JSON object key) that
	// produced the error, when it is known.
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
// working (for example against *strconv.NumError, validator errors or
// context.Canceled).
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

// Role-based aliases for the stable field-error contract. They are identical
// types, so errors.As against either name works with errors produced by the
// atomic multi-source binder.
type (
	BindFieldError  = FieldError
	BindFieldErrors = FieldErrors
)

// newFieldError builds a FieldError, defaulting the message to the underlying
// error text.
func newFieldError(field, key, kind string, err error) *FieldError {
	fe := &FieldError{Field: field, Key: key, Kind: kind, Err: err}
	if err != nil {
		fe.Message = err.Error()
	}
	return fe
}

func unknownFieldError(path, key, codecPrefix string) *FieldError {
	return &FieldError{
		Field:   path,
		Key:     key,
		Kind:    FieldErrorUnknownField,
		Message: fmt.Sprintf("%sunknown field %q", codecPrefix, key),
	}
}

func duplicateKeyError(path, key string) *FieldError {
	return &FieldError{
		Field:   path,
		Key:     key,
		Kind:    FieldErrorDuplicateKey,
		Message: fmt.Sprintf("duplicate JSON key %q", key),
	}
}

// commitAtomic runs bind against a detached working value of the same type
// as the destination pointed to by obj. The working value is committed to obj
// only when bind succeeds, so a failed binding never leaves the caller's
// destination partially updated.
//
// For struct destinations the working value starts as a shallow copy of the
// current destination: this keeps the atomicity guarantee while preserving
// values the request does not mention. Map destinations start empty because
// the binders replace or fill them wholesale.
func commitAtomic(obj any, bind func(dst any) error) error {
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
		shadow.Elem().Set(reflect.MakeMap(elem.Type()))
	}

	if err := bind(shadow.Interface()); err != nil {
		return err
	}
	elem.Set(shadow.Elem())
	return nil
}

// validateAtomic runs the configured validator and normalizes the default
// validator's field errors into a FieldErrors collection with stable,
// tag-key paths. Infrastructure errors and validators returning other error
// types (for example Gin's SliceValidationError for a top-level slice) are
// returned unchanged to preserve their existing contracts.
func validateAtomic(dst any) error {
	if Validator == nil {
		return nil
	}
	err := Validator.ValidateStruct(dst)
	if err == nil {
		return nil
	}
	if fes := validatorFieldErrors(dst, err); len(fes) > 0 {
		return fes
	}
	return err
}

// validatorFieldErrors converts a validator.ValidationErrors value into
// locatable FieldError entries. It returns nil when err is not a default
// validator field-error collection.
func validatorFieldErrors(dst any, err error) FieldErrors {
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
		field, key := validatorMultiLocator(typ, ve)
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

// validatorMultiLocator maps a validator namespace (Go field path, possibly
// with slice indices) to the request tag-key path used by the multi-source
// binder. Fields may carry several source tags (json/form/header); the first
// resolvable tag name wins so the reported path matches the key the request
// actually used. It is best-effort and falls back to the validator namespace.
func validatorMultiLocator(t reflect.Type, ve validator.FieldError) (field, key string) {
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
		name := multiTagKey(sf)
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

// multiTagKey returns the request key a field is reachable under in the
// multi-source binder, preferring the JSON tag and falling back to form and
// header tags and finally the Go field name. A tag explicitly named "-"
// means the field is ignored by that source.
func multiTagKey(sf reflect.StructField) string {
	for _, tag := range []string{"json", "form", "header", "uri"} {
		tv := sf.Tag.Get(tag)
		if tv == "" {
			continue
		}
		name, _ := head(tv, ",")
		if name == "-" {
			continue
		}
		if name != "" {
			return name
		}
	}
	return sf.Name
}

// tagKeyFor returns the name component of a struct field tag for the given
// tag key ("" when the tag is absent or explicitly "-").
func tagKeyFor(sf reflect.StructField, tag string) string {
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

// resolvedTagKey returns the key the mapping walk resolves for a field: the
// tag's name component when present, otherwise the Go field name (see
// tryToSetValue).
func resolvedTagKey(sf reflect.StructField, tag string) string {
	if name := tagKeyFor(sf, tag); name != "" {
		return name
	}
	return sf.Name
}
