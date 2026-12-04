// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package binding

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"errors"
	"io"
	"net/http"
	"net/textproto"
	"reflect"
	"strings"

	"github.com/gin-gonic/gin/codec/json"
)

// MultiSource identifies one request data layer merged by the atomic
// multi-source binder.
type MultiSource uint8

const (
	// SourceQuery is the URL query string, mapped with the "form" tag
	// (same convention as Query).
	SourceQuery MultiSource = 1 << iota
	// SourceForm is the request body form: application/x-www-form-urlencoded
	// fields (PostForm) or multipart/form-data values and files. Mapped with
	// the "form" tag.
	SourceForm
	// SourceHeader is the HTTP request headers, mapped with the "header" tag.
	SourceHeader
	// SourceJSON is the JSON request body, mapped with the "json" tag.
	SourceJSON

	// SourceAll enables every supported source.
	SourceAll MultiSource = SourceQuery | SourceForm | SourceHeader | SourceJSON
)

// multiConfig tunes a converged multi-source binding.
type multiConfig struct {
	sources             MultiSource
	strictUnknown       bool
	detectDuplicateJSON bool
}

// MultiBindOption customizes a BindMulti call.
type MultiBindOption func(*multiConfig)

// defaultMultiConfig is the contract for the converged binder: all four
// sources participate, unknown keys are reported and duplicate JSON keys
// are rejected.
func defaultMultiConfig() multiConfig {
	return multiConfig{
		sources:             SourceAll,
		strictUnknown:       true,
		detectDuplicateJSON: true,
	}
}

func resolveMultiConfig(opts []MultiBindOption) multiConfig {
	cfg := defaultMultiConfig()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.sources == 0 {
		cfg.sources = SourceAll
	}
	return cfg
}

// WithMultiSources restricts the converged binding to the given sources.
// Sources are always applied in the canonical priority order
// query -> form -> header -> JSON regardless of the order passed here; a
// later source overrides earlier values for the same destination field.
func WithMultiSources(sources ...MultiSource) MultiBindOption {
	return func(c *multiConfig) {
		var mask MultiSource
		for _, s := range sources {
			mask |= s
		}
		c.sources = mask
	}
}

// WithStrictUnknownFields toggles collection of request keys that no
// destination field accepts. It defaults to true for the multi-source
// binder so unknown keys produce diagnosable FieldErrors.
func WithStrictUnknownFields(strict bool) MultiBindOption {
	return func(c *multiConfig) { c.strictUnknown = strict }
}

// WithDetectDuplicateJSONKeys toggles rejection of repeated JSON object
// keys. It defaults to true.
func WithDetectDuplicateJSONKeys(detect bool) MultiBindOption {
	return func(c *multiConfig) { c.detectDuplicateJSON = detect }
}

// MultiBinder is the Binding implementation that converges query, form,
// header and JSON data into one atomic result. Every source is decoded into
// a detached working copy; defaults are filled by the tag mapping; the
// validator runs once; the caller's struct is committed only when every
// stage succeeds.
type MultiBinder struct{}

// Name implements Binding.
func (MultiBinder) Name() string {
	return "multi"
}

// Bind implements Binding for use with Context.ShouldBindWith /
// MustBindWith. It reads the request body exactly once.
func (MultiBinder) Bind(req *http.Request, obj any) error {
	return BindMulti(req, obj)
}

// Compile-time assertion.
var _ Binding = MultiBinder{}

// Exported binder instances. Multi is the canonical converged binder;
// Atomic and All are explicit aliases for the same behavior so callers can
// name the contract they mean.
var (
	Multi  Binding = MultiBinder{}
	Atomic Binding = MultiBinder{}
	All    Binding = MultiBinder{}
)

// Type aliases for callers that prefer a role-based name for the converged
// binder implementation.
type (
	AtomicBinder      = MultiBinder
	MultiSourceBinder = MultiBinder
	AllBinder         = MultiBinder
)

// BindAll and MultiBind are function aliases for BindMulti.
var (
	BindAll   = BindMulti
	MultiBind = BindMulti
)

// BindMulti converges all configured sources of req into obj as a single
// atomic result. On success obj is updated once with the fully decoded and
// validated value. On failure obj is left exactly as it was and the returned
// error is usually a FieldErrors collection carrying stable field paths.
//
// Source priority (later wins for a field populated by multiple sources):
//
//	query  (URL query, "form" tag)
//	  -> form (urlencoded/multipart body, "form" tag)
//	  -> header ("header" tag)
//	  -> JSON body ("json" tag)
func BindMulti(req *http.Request, obj any, opts ...MultiBindOption) error {
	cfg := resolveMultiConfig(opts)
	if req == nil {
		return errors.New("invalid request")
	}
	body, err := readBodyWithContext(req.Context(), req.Body)
	if err != nil {
		return err
	}
	return bindMultiWithBody(req, obj, body, cfg)
}

// BindAtomic is an alias for BindMulti emphasizing the atomic commit
// guarantee.
func BindAtomic(req *http.Request, obj any, opts ...MultiBindOption) error {
	return BindMulti(req, obj, opts...)
}

// BindMultiBody is like BindMulti but uses body as the already-read request
// body. It is used by Context methods that cache the raw body per request so
// repeated binding calls never re-read a consumed stream.
func BindMultiBody(req *http.Request, obj any, body []byte, opts ...MultiBindOption) error {
	cfg := resolveMultiConfig(opts)
	if req == nil {
		return errors.New("invalid request")
	}
	return bindMultiWithBody(req, obj, body, cfg)
}

// readBodyWithContext reads r in a goroutine and aborts as soon as ctx is
// canceled, so a disconnected client can never keep the binding pipeline
// waiting on a body read.
func readBodyWithContext(ctx context.Context, r io.Reader) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	type readResult struct {
		body []byte
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		b, err := io.ReadAll(r)
		done <- readResult{body: b, err: err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-done:
		return res.body, res.err
	}
}

func ctxAlive(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}

// multiBodyIsJSON reports whether the request body should be decoded as
// JSON. It trusts an explicit JSON content type (including parameters and
// "+json" suffixes) and otherwise falls back to the payload prefix so
// requests that omit Content-Type still bind correctly.
func multiBodyIsJSON(req *http.Request, body []byte) bool {
	if ct := req.Header.Get("Content-Type"); ct != "" {
		media := ct
		if i := strings.IndexAny(media, "; \t"); i >= 0 {
			media = media[:i]
		}
		media = strings.ToLower(strings.TrimSpace(media))
		if media == MIMEJSON || strings.HasSuffix(media, "+json") {
			return true
		}
		// An explicit non-JSON media type (form, multipart, xml, ...) wins
		// over payload sniffing.
		return false
	}
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	return len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[')
}

func canonicalHeaderKey(key string) string {
	return textproto.CanonicalMIMEHeaderKey(key)
}

// standardRequestHeaders are transport/framework headers that may be present
// on a real server request without corresponding struct fields. They are
// exempt from header unknown-field diagnostics; custom (often X-*) headers
// that no field maps still produce errors.
var standardRequestHeaders = func() map[string]struct{} {
	names := []string{
		"Host", "User-Agent", "Content-Type", "Content-Length", "Content-Encoding",
		"Accept", "Accept-Encoding", "Accept-Language", "Accept-Charset", "Accept-Datetime",
		"Cache-Control", "Connection", "Cookie", "Set-Cookie", "Referer", "Origin",
		"Date", "Authorization", "Proxy-Authorization", "Proxy-Authenticate",
		"If-Match", "If-Modified-Since", "If-None-Match", "If-Range",
		"If-Unmodified-Since", "Max-Forwards", "Pragma", "Range", "TE", "Trailer",
		"Transfer-Encoding", "Upgrade", "Via", "Warning", "Expect", "DNT",
		"X-Requested-With", "X-Forwarded-For", "X-Forwarded-Host",
		"X-Forwarded-Proto", "X-Forwarded-Port", "X-Real-IP", "X-Request-ID",
		"X-Correlation-ID", "X-Trace-Id", "X-Trace-ID", "X-Span-Id",
		"Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest", "Sec-Fetch-User",
		"Sec-Ch-Ua", "Sec-Ch-Ua-Mobile", "Sec-Ch-Ua-Platform",
		"Upgrade-Insecure-Requests", "Priority", "Fetch-Metadata",
	}
	m := make(map[string]struct{}, len(names))
	for _, n := range names {
		m[textproto.CanonicalMIMEHeaderKey(n)] = struct{}{}
	}
	return m
}()

func bindMultiWithBody(req *http.Request, obj any, body []byte, cfg multiConfig) error {
	ctx := req.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctxAlive(ctx); err != nil {
		return err
	}

	rv := reflect.ValueOf(obj)
	if rv.Kind() != reflect.Ptr || rv.IsNil() {
		return errors.New("binding: multi-source binding requires a non-nil pointer to a struct")
	}
	elem := rv.Elem()
	if elem.Kind() != reflect.Struct {
		return errors.New("binding: multi-source binding requires a pointer to a struct")
	}

	// Detached working copy seeded with the caller's current value. All
	// sources decode into this shadow; the caller's object is committed
	// only after decoding, defaults and validation all succeed.
	shadow := reflect.New(elem.Type())
	shadow.Elem().Set(elem)
	dst := shadow.Interface()
	dstVal := shadow.Elem()

	if body == nil {
		body = []byte{}
	}
	// Point the standard form parsers at the already-read bytes so body I/O
	// happens exactly once and a consumed request stream cannot break them.
	req.Body = io.NopCloser(bytes.NewReader(body))

	problems := make(FieldErrors, 0)

	// Layer 1: URL query parameters (form tag).
	if cfg.sources&SourceQuery != 0 {
		if err := ctxAlive(ctx); err != nil {
			return err
		}
		var values map[string][]string
		if req.URL != nil {
			values = req.URL.Query()
		}
		c := newMultiFieldCollector()
		mappingCollectMulti(dstVal, emptyField, formSource(values), "form", c)
		problems = append(problems, c.errs...)
		if cfg.strictUnknown {
			problems = append(problems, scanUnknownFlatKeys(dstVal.Type(), values, "form", false, nil)...)
		}
	}

	// Layer 2: form body (urlencoded or multipart) (form tag).
	if cfg.sources&SourceForm != 0 {
		if err := ctxAlive(ctx); err != nil {
			return err
		}
		formErrs, err := bindMultiFormLayer(req, dstVal, cfg)
		if err != nil {
			return err
		}
		problems = append(problems, formErrs...)
	}

	// Layer 3: request headers (header tag).
	if cfg.sources&SourceHeader != 0 {
		if err := ctxAlive(ctx); err != nil {
			return err
		}
		c := newMultiFieldCollector()
		mappingCollectMulti(dstVal, emptyField, headerSource(req.Header), "header", c)
		problems = append(problems, c.errs...)
		if cfg.strictUnknown {
			problems = append(problems, scanUnknownFlatKeys(dstVal.Type(), req.Header, "header", true, standardRequestHeaders)...)
		}
	}

	// Layer 4: JSON body (json tag). The body is only interpreted as JSON
	// when it is non-empty and the content type says so or the payload itself
	// looks like a JSON object/array; a urlencoded form body must not be fed
	// to the JSON decoder and an empty body contributes no JSON source.
	if cfg.sources&SourceJSON != 0 && len(bytes.TrimSpace(body)) > 0 && multiBodyIsJSON(req, body) {
		if err := ctxAlive(ctx); err != nil {
			return err
		}
		if cfg.detectDuplicateJSON {
			problems = append(problems, scanDuplicateJSONKeys(body)...)
		}
		if cfg.strictUnknown {
			problems = append(problems, collectJSONUnknownFields(body, dst)...)
		}
		decoder := json.API.NewDecoder(bytes.NewReader(body))
		if EnableDecoderUseNumber {
			decoder.UseNumber()
		}
		if err := decoder.Decode(dst); err != nil {
			problems = append(problems, normalizeJSONDecodeError(dst, err)...)
		}
	}

	if len(problems) > 0 {
		return problems
	}

	if err := validateAtomic(dst); err != nil {
		return err
	}

	// All stages succeeded: publish the result atomically.
	elem.Set(shadow.Elem())
	return nil
}

// bindMultiFormLayer decodes the body-form source into the shadow using the
// same parsing rules as the Form/FormMultipart binders, but collects every
// locatable error. It returns a non-field error only for request parsing
// failures (for example a malformed multipart payload).
func bindMultiFormLayer(req *http.Request, dstVal reflect.Value, cfg multiConfig) (FieldErrors, error) {
	if err := req.ParseForm(); err != nil {
		return nil, err
	}
	if err := req.ParseMultipartForm(defaultMemory); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return nil, err
	}

	c := newMultiFieldCollector()

	if req.MultipartForm != nil {
		mappingCollectMulti(dstVal, emptyField, (*multipartRequest)(req), "form", c)
		if cfg.strictUnknown {
			keys := make(map[string][]string, len(req.MultipartForm.Value)+len(req.MultipartForm.File))
			for k, v := range req.MultipartForm.Value {
				keys[k] = v
			}
			for k := range req.MultipartForm.File {
				keys[k] = nil
			}
			c.errs = append(c.errs, scanUnknownFlatKeys(dstVal.Type(), keys, "form", false, nil)...)
		}
		return c.errs, nil
	}

	// PostForm holds only the urlencoded body fields; the query string is a
	// separate, lower-priority layer handled above. Using the body-only map
	// (instead of req.Form, which merges the query) keeps source priority
	// explicit and avoids decoding the same values twice. A nil/empty
	// PostForm simply means this request has no urlencoded form body.
	source := req.PostForm
	mappingCollectMulti(dstVal, emptyField, formSource(source), "form", c)
	if cfg.strictUnknown {
		c.errs = append(c.errs, scanUnknownFlatKeys(dstVal.Type(), source, "form", false, nil)...)
	}
	return c.errs, nil
}

// normalizeJSONDecodeError turns a JSON decoder failure into locatable
// FieldError entries where the codec exposes a struct field path. Other
// failures (syntax errors, io errors) are carried as a single FieldError
// wrapping the original error so errors.Is/As keep working.
func normalizeJSONDecodeError(dst any, err error) FieldErrors {
	var typeErr *stdjson.UnmarshalTypeError
	if errors.As(err, &typeErr) && typeErr.Field != "" {
		field, key := goPathToTagLocator(reflect.TypeOf(dst), typeErr.Field)
		return FieldErrors{newFieldError(field, key, FieldErrorInvalidValue, err)}
	}
	return FieldErrors{newFieldError("", "", FieldErrorInvalidValue, err)}
}

// goPathToTagLocator maps an encoding/json field stack such as
// "Req.Items[0].Name" to the request tag-key path used by the multi-source
// binder. It is best-effort and falls back to the raw path.
func goPathToTagLocator(t reflect.Type, path string) (field, key string) {
	segments := splitNamespace(path)
	if len(segments) == 0 {
		return path, ""
	}

	for t != nil && t.Kind() == reflect.Ptr {
		t = t.Elem()
	}

	cur := t
	if cur != nil && cur.Name() != "" && segments[0].name == cur.Name() {
		segments = segments[1:]
	}

	parts := make([]string, 0, len(segments))
	leafKey := ""
	for _, seg := range segments {
		for cur != nil && cur.Kind() == reflect.Ptr {
			cur = cur.Elem()
		}
		if cur == nil || cur.Kind() != reflect.Struct {
			parts = append(parts, seg.name)
			continue
		}
		sf, ok := cur.FieldByName(seg.name)
		if !ok {
			// The encoder may already report the tag key rather than the Go
			// field name; keep the segment as-is.
			parts = append(parts, seg.name)
			continue
		}
		name := multiTagKey(sf)
		if name == "" {
			name = sf.Name
		}
		if seg.index != "" {
			parts = append(parts, name+"["+seg.index+"]")
		} else {
			parts = append(parts, name)
		}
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

	return strings.Join(parts, "."), leafKey
}
