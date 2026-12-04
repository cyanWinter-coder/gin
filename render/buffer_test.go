// Copyright 2026 Gin Core Team. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package render

import (
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPreRenderDoesNotCommit verifies a PreRender encodes entirely into the
// buffer: no status code or body byte reaches the underlying response writer
// until an explicit commit happens later.
func TestPreRenderDoesNotCommit(t *testing.T) {
	rec := httptest.NewRecorder()
	buf := AcquireBuffer()
	defer ReleaseBuffer(buf)

	require.NoError(t, (JSON{Data: map[string]string{"foo": "bar"}}).PreRender(rec, buf))

	assert.Equal(t, 200, rec.Code, "no status must reach the recorder")
	assert.Empty(t, rec.Body.String(), "no body must reach the recorder")
	assert.NotEmpty(t, buf.String(), "the representation must be buffered")
}

// TestAcquireReleaseBufferRoundTrip verifies pooled buffers are reset on
// acquire. sync.Pool may garbage-collect entries, so pointer identity is not
// asserted.
func TestAcquireReleaseBufferRoundTrip(t *testing.T) {
	for range 10 {
		buf := AcquireBuffer()
		_, err := buf.WriteString("payload")
		require.NoError(t, err)
		ReleaseBuffer(buf)

		again := AcquireBuffer()
		assert.Zero(t, again.Len(), "acquired buffer must be reset")
		ReleaseBuffer(again)
	}
}

// TestReleaseBufferNil verifies nil releases are safe. ReleaseBuffer itself
// is a single-shot primitive; idempotent multi-release is provided by
// RenderResult.Release, which tracks its own state.
func TestReleaseBufferNil(t *testing.T) {
	ReleaseBuffer(nil)
	buf := AcquireBuffer()
	ReleaseBuffer(buf)
}

// TestBufferPoolConcurrent verifies concurrent acquire/release cycles do not
// race. Each buffer is fully owned within a single acquire/release iteration.
func TestBufferPoolConcurrent(t *testing.T) {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				func() {
					buf := AcquireBuffer()
					defer ReleaseBuffer(buf)
					if _, err := buf.WriteString("concurrent payload"); err != nil {
						mu.Lock()
						errs = append(errs, err)
						mu.Unlock()
					}
				}()
			}
		}()
	}
	wg.Wait()
	require.Empty(t, errs)
}

// TestBufferPoolReleaseSizeGuard verifies the capacity contract directly:
// buffers at or below the limit are poolable, larger ones are not. sync.Pool
// retention itself is implementation-defined and not asserted.
func TestBufferPoolReleaseSizeGuard(t *testing.T) {
	within := AcquireBuffer()
	_, err := within.Write(make([]byte, maxPooledBuffer))
	require.NoError(t, err)
	require.LessOrEqual(t, within.Cap(), maxPooledBuffer)
	assert.NotPanics(t, func() { ReleaseBuffer(within) })

	oversized := AcquireBuffer()
	_, err = oversized.Write(make([]byte, maxPooledBuffer+1))
	require.NoError(t, err)
	require.Greater(t, oversized.Cap(), maxPooledBuffer)
	// Dropping an oversized buffer must be safe.
	assert.NotPanics(t, func() { ReleaseBuffer(oversized) })
	ReleaseBuffer(nil)
}

// xmlBody is an XML-encodable representation for pre-render checks.
type xmlBody struct {
	Foo string `xml:"foo"`
}

// TestPreRenderDoesNotSetContentTypeWhenPresent ensures all buffered
// renderers respect a pre-existing Content-Type header.
func TestPreRenderDoesNotSetContentTypeWhenPresent(t *testing.T) {
	renderers := []PreRender{
		JSON{Data: map[string]string{"foo": "bar"}},
		XML{Data: xmlBody{Foo: "bar"}},
		YAML{Data: map[string]string{"foo": "bar"}},
		TOML{Data: map[string]string{"foo": "bar"}},
		String{Format: "plain"},
	}
	for _, r := range renderers {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/custom")
		buf := AcquireBuffer()
		require.NoError(t, r.PreRender(rec, buf))
		assert.Equal(t, "application/custom", rec.Header().Get("Content-Type"))
		assert.NotEmpty(t, buf.Bytes())
		ReleaseBuffer(buf)
	}
}

// TestStreamMarker verifies Reader advertises the streaming contract while
// buffered renderers do not.
func TestStreamMarker(t *testing.T) {
	var _ StreamRender = Reader{}

	if _, ok := any(JSON{}).(StreamRender); ok {
		t.Fatal("JSON must not be classified as streaming")
	}
	if _, ok := any(Reader{}).(PreRender); ok {
		t.Fatal("Reader must not be classified as pre-renderable")
	}
}
