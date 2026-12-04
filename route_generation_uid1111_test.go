// Copyright 2026 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// uid1111Serve performs one in-process request and returns the recorder.
func uid1111Serve(t *testing.T, r http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, target, nil))
	return w
}

// uid1111RecoverPanic runs fn and returns the recovered panic as a string.
func uid1111RecoverPanic(fn func()) (msg string, panicked bool) {
	defer func() {
		if rec := recover(); rec != nil {
			panicked = true
			msg = fmt.Sprint(rec)
		}
	}()
	fn()
	return "", false
}

func uid1111Handler(body string) HandlerFunc {
	return func(c *Context) { c.String(http.StatusOK, body) }
}

func uid1111AddEntry(method, path string, h HandlerFunc) RouteEntry {
	return RouteEntry{Method: method, Path: path, Handlers: HandlersChain{h}}
}

// TestUID1111CommitPublishesGeneration verifies the happy path: a change is
// validated, published as generation 1, visible to new requests and listed
// by Routes/Generation inspectors while the legacy table stays intact.
func TestUID1111CommitPublishesGeneration(t *testing.T) {
	r := New()
	r.GET("/old", uid1111Handler("old"))

	res, err := r.ApplyRouteChange(context.Background(), &RouteChange{
		ID:     "add-new",
		Reason: "add the v2 endpoint",
		Add:    []RouteEntry{uid1111AddEntry(http.MethodGet, "/new", uid1111Handler("new"))},
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, ChangeStatusCommitted, res.Status)
	assert.False(t, res.Duplicate)
	assert.Equal(t, uint64(1), res.Generation)
	assert.Equal(t, uint64(0), res.PreviousGeneration)
	assert.Equal(t, 1, res.Added)
	assert.Equal(t, 2, res.RouteCount)
	assert.False(t, res.CommittedAt.IsZero())

	assert.Equal(t, uint64(1), r.CurrentRouteGeneration())
	view := r.CurrentRouteView()
	require.NotNil(t, view)
	assert.Equal(t, uint64(1), view.Generation())
	assert.Equal(t, "add-new", view.ChangeID())
	assert.Equal(t, 2, view.RouteCount())
	assert.Len(t, r.RouteGenerations(), 1)

	w := uid1111Serve(t, r, http.MethodGet, "/old")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "old", w.Body.String())

	w = uid1111Serve(t, r, http.MethodGet, "/new")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "new", w.Body.String())

	// The historical registration table is unchanged; the published view is
	// what Routes() reports now and it enumerates both the inherited seed
	// and the new route.
	paths := map[string]bool{}
	for _, ri := range r.Routes() {
		paths[ri.Method+" "+ri.Path] = true
	}
	assert.True(t, paths["GET /old"])
	assert.True(t, paths["GET /new"])

	rec, ok := r.RouteChangeResult("add-new")
	require.True(t, ok)
	assert.Equal(t, ChangeStatusCommitted, rec.Status)
	assert.Equal(t, uint64(1), rec.Generation)

	events := r.RouteChangeEvents()
	require.Len(t, events, 1)
	assert.Equal(t, "add-new", events[0].ID)
}

// TestUID1111ConflictFailureKeepsOldViewAndNamesSource is the core atomicity
// contract for the new API: a conflicting change fails with a structured
// error naming both sources, the confirmed generation stays at 0 and the
// old routes keep serving. The same ID is recoverable after the conflicting
// route is removed.
func TestUID1111ConflictFailureKeepsOldViewAndNamesSource(t *testing.T) {
	r := New()
	r.GET("/users/:id", func(c *Context) { c.String(http.StatusOK, "id:"+c.Param("id")) })
	before := len(r.Routes())

	bad := &RouteChange{
		ID: "add-name",
		Add: []RouteEntry{uid1111AddEntry(http.MethodGet, "/users/:name",
			func(c *Context) { c.String(http.StatusOK, "name:"+c.Param("name")) })},
	}
	res, err := r.ApplyRouteChange(context.Background(), bad)
	require.Error(t, err)
	require.NotNil(t, res)
	assert.Equal(t, ChangeStatusFailed, res.Status)
	assert.Equal(t, uint64(0), res.Generation)
	assert.NotZero(t, res.Attempt)

	var conflict *RouteConflictError
	require.True(t, errors.As(err, &conflict), "expected *RouteConflictError, got %T: %v", err, err)
	assert.True(t, errors.Is(err, ErrRouteChangeConflict))
	assert.Equal(t, "add-name", conflict.ChangeID)
	assert.Equal(t, http.MethodGet, conflict.Method)
	assert.Equal(t, "/users/:name", conflict.Path)
	assert.Contains(t, err.Error(), "/users/:name")
	assert.Contains(t, err.Error(), "/users/:id")
	assert.Contains(t, err.Error(), "conflicts with existing wildcard")
	require.NotNil(t, res.Conflict)
	assert.Equal(t, "/users/:name", res.Conflict.NewPath)
	assert.Equal(t, "/users/:id", res.Conflict.ExistingPath)

	// Confirmed state untouched.
	assert.Equal(t, uint64(0), r.CurrentRouteGeneration())
	assert.Equal(t, before, len(r.Routes()))
	w := uid1111Serve(t, r, http.MethodGet, "/users/7")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "id:7", w.Body.String())

	// The failure is recoverable from the ledger.
	rec, ok := r.RouteChangeResult("add-name")
	require.True(t, ok)
	assert.Equal(t, ChangeStatusFailed, rec.Status)
	require.NotNil(t, rec.Conflict)

	// Remove the conflicting route in a separate confirmed change.
	rmRes, err := r.ApplyRouteChange(context.Background(), &RouteChange{
		ID:     "remove-id",
		Remove: []RouteRef{{Method: http.MethodGet, Path: "/users/:id"}},
	})
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusCommitted, rmRes.Status)
	assert.Equal(t, uint64(1), rmRes.Generation)
	assert.Equal(t, 1, rmRes.Removed)

	// Resubmitting the SAME change ID retries and now commits; the failed
	// attempt did not occupy the idempotency key.
	retry, err := r.ApplyRouteChange(context.Background(), bad)
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusCommitted, retry.Status)
	assert.Equal(t, uint64(2), retry.Generation)
	assert.Equal(t, 2, retry.Attempt)

	w = uid1111Serve(t, r, http.MethodGet, "/users/42")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "name:42", w.Body.String())

	// The recovered ledger record is the confirmed outcome.
	confirmed, ok := r.RouteChangeResult("add-name")
	require.True(t, ok)
	assert.Equal(t, ChangeStatusCommitted, confirmed.Status)
}

// TestUID1111InvalidSpecRejectedWithoutPublish covers parameter/method/path
// validation failures and ensures no generation is created.
func TestUID1111InvalidSpecRejectedWithoutPublish(t *testing.T) {
	cases := []struct {
		name   string
		change *RouteChange
	}{
		{"nil change", nil},
		{"bad method", &RouteChange{ID: "bad-method", Add: []RouteEntry{{Method: "get", Path: "/x", Handlers: HandlersChain{uid1111Handler("x")}}}}},
		{"path without slash", &RouteChange{ID: "bad-path", Add: []RouteEntry{{Method: http.MethodGet, Path: "x", Handlers: HandlersChain{uid1111Handler("x")}}}}},
		{"no handlers", &RouteChange{ID: "no-handlers", Add: []RouteEntry{{Method: http.MethodGet, Path: "/x"}}}},
		{"double wildcard segment", &RouteChange{ID: "double-wild", Add: []RouteEntry{uid1111AddEntry(http.MethodGet, "/:foo:bar", uid1111Handler("x"))}}},
		{"catch-all not at end", &RouteChange{ID: "catch-mid", Add: []RouteEntry{uid1111AddEntry(http.MethodGet, "/x/*f/y", uid1111Handler("x"))}}},
		{"invalid escape", &RouteChange{ID: "bad-escape", Add: []RouteEntry{uid1111AddEntry(http.MethodGet, `/bad\escape`, uid1111Handler("x"))}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := New()
			res, err := r.ApplyRouteChange(context.Background(), tc.change)
			require.Error(t, err)
			if tc.change != nil {
				assert.Equal(t, ChangeStatusFailed, res.Status)
				assert.True(t, res.IsFailed())
			}
			assert.Equal(t, uint64(0), r.CurrentRouteGeneration())
			assert.Empty(t, r.RouteGenerations())
		})
	}
}

// TestUID1111DuplicateSubmissionIsIdempotent verifies that repeating the same
// change (same ID, same content with empty ID, or same ID through a fresh
// group builder) yields a distinguishable Duplicate result that reuses the
// original generation and never doubles routes.
func TestUID1111DuplicateSubmissionIsIdempotent(t *testing.T) {
	r := New()
	h := uid1111Handler("ok")
	chain := HandlersChain{h}

	ch := &RouteChange{ID: "idem", Add: []RouteEntry{{Method: http.MethodGet, Path: "/idem", Handlers: chain}}}
	first, err := r.ApplyRouteChange(context.Background(), ch)
	require.NoError(t, err)
	require.Equal(t, ChangeStatusCommitted, first.Status)
	require.Equal(t, uint64(1), first.Generation)

	second, err := r.ApplyRouteChange(context.Background(), ch)
	require.NoError(t, err, "duplicate submission is an idempotent success")
	require.NotNil(t, second)
	assert.Equal(t, ChangeStatusDuplicate, second.Status)
	assert.True(t, second.IsDuplicate())
	assert.True(t, second.Committed())
	assert.Equal(t, uint64(1), second.Generation)
	assert.Equal(t, "idem", second.ID)
	assert.Equal(t, "idem", second.DuplicateOf)
	assert.Equal(t, first.CommittedAt, second.CommittedAt)

	// The confirmed ledger entry remains the committed original.
	rec, ok := r.RouteChangeResult("idem")
	require.True(t, ok)
	assert.Equal(t, ChangeStatusCommitted, rec.Status)
	assert.Equal(t, 1, rec.RouteCount)

	// Same ID through a brand-new group builder and freshly combined chain.
	viaBuilder, err := r.Group("/").Change("idem").GET("/idem", h).Apply(context.Background())
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusDuplicate, viaBuilder.Status)
	assert.Equal(t, uint64(1), viaBuilder.Generation)

	// Identical content with no ID is deduplicated by fingerprint.
	fpA := &RouteChange{Add: []RouteEntry{{Method: http.MethodGet, Path: "/fp", Handlers: HandlersChain{h}}}}
	fpResA, err := r.ApplyRouteChange(context.Background(), fpA)
	require.NoError(t, err)
	require.Equal(t, ChangeStatusCommitted, fpResA.Status)

	fpB := &RouteChange{Add: []RouteEntry{{Method: http.MethodGet, Path: "/fp", Handlers: HandlersChain{h}}}}
	fpResB, err := r.ApplyRouteChange(context.Background(), fpB)
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusDuplicate, fpResB.Status)
	assert.True(t, fpResB.Duplicate)
	assert.Equal(t, fpResA.ID, fpResB.DuplicateOf)
	assert.Equal(t, uint64(2), fpResB.Generation)

	// No route was duplicated.
	assert.Equal(t, 2, r.CurrentRouteView().RouteCount())
	w := uid1111Serve(t, r, http.MethodGet, "/idem")
	assert.Equal(t, http.StatusOK, w.Code)
	w = uid1111Serve(t, r, http.MethodGet, "/fp")
	assert.Equal(t, http.StatusOK, w.Code)
}

// TestUID1111CanceledChangeIsDistinguishableAndRecoverable verifies the
// Canceled outcome class, error chain, ledger record and retry.
func TestUID1111CanceledChangeIsDistinguishableAndRecoverable(t *testing.T) {
	r := New()
	r.GET("/keep", uid1111Handler("keep"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ch := &RouteChange{ID: "cancel-me", Add: []RouteEntry{uid1111AddEntry(http.MethodGet, "/new", uid1111Handler("new"))}}

	res, err := r.ApplyRouteChange(ctx, ch)
	require.Error(t, err)
	require.NotNil(t, res)
	assert.Equal(t, ChangeStatusCanceled, res.Status)
	assert.True(t, res.IsCanceled())
	assert.False(t, res.Committed())
	assert.True(t, errors.Is(err, ErrRouteChangeCanceled))
	assert.True(t, errors.Is(err, context.Canceled))
	assert.Equal(t, uint64(0), res.Generation)

	assert.Equal(t, uint64(0), r.CurrentRouteGeneration())
	rec, ok := r.RouteChangeResult("cancel-me")
	require.True(t, ok)
	assert.Equal(t, ChangeStatusCanceled, rec.Status)

	// Unknown IDs and missing active cancellations are reported honestly.
	assert.Equal(t, ChangeStatus(""), r.RouteChangeStatus("never-submitted"))
	assert.False(t, r.CancelRouteChange("cancel-me"))

	// Retry with a live context and the same ID commits.
	retry, err := r.ApplyRouteChange(context.Background(), ch)
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusCommitted, retry.Status)
	assert.Equal(t, uint64(1), retry.Generation)
	w := uid1111Serve(t, r, http.MethodGet, "/new")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "new", w.Body.String())
	w = uid1111Serve(t, r, http.MethodGet, "/keep")
	assert.Equal(t, http.StatusOK, w.Code)
}

// TestUID1111CancelActiveAttempt exercises the cooperative cancellation
// registry through an already-cancelable attempt context at a checkpoint.
func TestUID1111CancelActiveAttempt(t *testing.T) {
	m := newRouteManager(New())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := m.apply(ctx, &RouteChange{ID: "active-cancel", Add: []RouteEntry{
		uid1111AddEntry(http.MethodGet, "/x", uid1111Handler("x")),
	}})
	require.Error(t, err)
	assert.Equal(t, ChangeStatusCanceled, res.Status)
	assert.True(t, errors.Is(err, context.Canceled))
	assert.False(t, m.current.Load() != nil)
}

// TestUID1111InFlightRequestPinsGen0AcrossFirstPublish uses a barrier inside
// the /a handler and a HandleContext re-dispatch to /b after the publish has
// replaced /b. The in-flight request must keep resolving the start-time
// table and observe the old handler.
func TestUID1111InFlightRequestPinsGen0AcrossFirstPublish(t *testing.T) {
	r := New()
	r.RedirectTrailingSlash = false

	r.GET("/b", uid1111Handler("old-b"))
	aStarted := make(chan struct{})
	releaseA := make(chan struct{})
	r.GET("/a", func(c *Context) {
		close(aStarted)
		<-releaseA
		c.Request.URL.Path = "/b"
		r.HandleContext(c)
	})

	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodGet, "/a", nil)
	done := make(chan struct{})
	var code1 int
	var body1 string
	go func() {
		r.ServeHTTP(w1, req1)
		code1 = w1.Code
		body1 = w1.Body.String()
		close(done)
	}()

	select {
	case <-aStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the /a handler never started")
	}

	// Publish generation 1 replacing /b.
	res, err := r.ApplyRouteChange(context.Background(), &RouteChange{
		ID:     "replace-b",
		Remove: []RouteRef{{Method: http.MethodGet, Path: "/b"}},
		Add:    []RouteEntry{uid1111AddEntry(http.MethodGet, "/b", uid1111Handler("new-b"))},
	})
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusCommitted, res.Status)

	// New requests already see the new view.
	w2 := uid1111Serve(t, r, http.MethodGet, "/b")
	assert.Equal(t, http.StatusOK, w2.Code)
	assert.Equal(t, "new-b", w2.Body.String())

	// Release the pinned request; its deferred re-dispatch must use gen 0.
	close(releaseA)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the pinned /a request did not finish")
	}
	assert.Equal(t, http.StatusOK, code1)
	assert.Equal(t, "old-b", body1, "in-flight request must stay on its start-time view")
}

// TestUID1111InFlightRequestPinsPublishedViewAcrossNextPublish pins a request
// that started on generation 1 (which contains both /x and the barrier /p)
// and re-dispatches after generation 2 is published; it must observe
// generation 1's handler for /x.
func TestUID1111InFlightRequestPinsPublishedViewAcrossNextPublish(t *testing.T) {
	r := New()
	r.RedirectTrailingSlash = false

	pStarted := make(chan struct{})
	releaseP := make(chan struct{})
	// Generation 1 contains the old /x handler and the barrier /p.
	_, err := r.ApplyRouteChange(context.Background(), &RouteChange{
		ID: "gen1",
		Add: []RouteEntry{
			uid1111AddEntry(http.MethodGet, "/x", uid1111Handler("gen1-x")),
			{
				Method: http.MethodGet, Path: "/p",
				Handlers: HandlersChain{func(c *Context) {
					close(pStarted)
					<-releaseP
					c.Request.URL.Path = "/x"
					r.HandleContext(c)
				}},
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, uint64(1), r.CurrentRouteGeneration())

	w1 := httptest.NewRecorder()
	done := make(chan struct{})
	var body1 string
	go func() {
		r.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/p", nil))
		body1 = w1.Body.String()
		close(done)
	}()
	select {
	case <-pStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the /p handler never started")
	}

	// Publish generation 2 replacing /x.
	_, err = r.ApplyRouteChange(context.Background(), &RouteChange{
		ID:     "gen2-replace-x",
		Remove: []RouteRef{{Method: http.MethodGet, Path: "/x"}},
		Add:    []RouteEntry{uid1111AddEntry(http.MethodGet, "/x", uid1111Handler("gen2-x"))},
	})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), r.CurrentRouteGeneration())

	w2 := uid1111Serve(t, r, http.MethodGet, "/x")
	assert.Equal(t, http.StatusOK, w2.Code)
	assert.Equal(t, "gen2-x", w2.Body.String())

	close(releaseP)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the pinned /p request did not finish")
	}
	assert.Equal(t, "gen1-x", body1, "a request pinned to generation 1 must not observe generation 2")
}

// TestUID1111Preserves404405TrailingSlashAndMiddleware drives the new group
// builder and asserts all historical routing semantics survive a published
// generation, including group/global middleware inheritance.
func TestUID1111Preserves404405TrailingSlashAndMiddleware(t *testing.T) {
	r := New() // RedirectTrailingSlash defaults to true; HandleMethodNotAllowed off.

	var seen []string
	globalMW := func(c *Context) {
		seen = append(seen, "global")
		c.Header("X-Global-MW", "1")
		c.Next()
	}
	groupMW := func(c *Context) {
		seen = append(seen, "group")
		c.Header("X-Group-MW", "1")
		c.Next()
	}
	r.Use(globalMW)
	v := r.Group("/api", groupMW)

	res, err := v.Change("api-routes").
		GET("/users/new", uid1111Handler("static-new")).
		GET("/users/:id", func(c *Context) { c.String(http.StatusOK, "param-"+c.Param("id")) }).
		POST("/users/new", uid1111Handler("new-post")).
		Apply(context.Background())
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusCommitted, res.Status)

	seen = nil
	w := uid1111Serve(t, r, http.MethodGet, "/api/users/42")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "param-42", w.Body.String())
	assert.Equal(t, "1", w.Header().Get("X-Global-MW"))
	assert.Equal(t, "1", w.Header().Get("X-Group-MW"))
	assert.Equal(t, []string{"global", "group"}, seen, "middleware must inherit global then group order")

	w = uid1111Serve(t, r, http.MethodGet, "/api/users/new")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "static-new", w.Body.String(), "static segment must win over :id")

	// Trailing-slash redirects keep status codes and Location.
	w = uid1111Serve(t, r, http.MethodGet, "/api/users/new/")
	assert.Equal(t, http.StatusMovedPermanently, w.Code)
	assert.Equal(t, "/api/users/new", w.Header().Get("Location"))

	w = uid1111Serve(t, r, http.MethodPost, "/api/users/new/")
	assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
	assert.Equal(t, "/api/users/new", w.Header().Get("Location"))

	// Unknown path is the default 404.
	w = uid1111Serve(t, r, http.MethodGet, "/api/does-not-exist")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, "404 page not found", w.Body.String())

	// With HandleMethodNotAllowed off (historical default), method mismatch
	// remains a 404.
	w = uid1111Serve(t, r, http.MethodDelete, "/api/users/new")
	assert.Equal(t, http.StatusNotFound, w.Code)

	// Enabling 405 after publish applies to the published view.
	r.HandleMethodNotAllowed = true
	w = uid1111Serve(t, r, http.MethodDelete, "/api/users/new")
	assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	allow := w.Header().Get("Allow")
	assert.Contains(t, allow, http.MethodGet)
	assert.Contains(t, allow, http.MethodPost)

	w = uid1111Serve(t, r, http.MethodPost, "/api/users/new")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "new-post", w.Body.String())
}

// TestUID1111RemoveRoutesCoversLegacyAndGenerated verifies removal of routes
// seeded through the old API, routes added by a generation, wildcard-method
// removal and idempotent missing removals.
func TestUID1111RemoveRoutesCoversLegacyAndGenerated(t *testing.T) {
	r := New()
	r.GET("/legacy-remove", uid1111Handler("legacy"))
	r.GET("/legacy-keep", uid1111Handler("keep"))

	res, err := r.ApplyRouteChange(context.Background(), &RouteChange{
		ID:     "rm-legacy",
		Remove: []RouteRef{{Method: http.MethodGet, Path: "/legacy-remove"}},
	})
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusCommitted, res.Status)
	assert.Equal(t, 1, res.Removed)

	w := uid1111Serve(t, r, http.MethodGet, "/legacy-remove")
	assert.Equal(t, http.StatusNotFound, w.Code)
	w = uid1111Serve(t, r, http.MethodGet, "/legacy-keep")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "keep", w.Body.String())

	// Add through the new builder, then remove through the builder.
	_, err = r.Change("add-dyn").GET("/dyn", uid1111Handler("dyn")).Apply(context.Background())
	require.NoError(t, err)
	w = uid1111Serve(t, r, http.MethodGet, "/dyn")
	assert.Equal(t, http.StatusOK, w.Code)

	rm, err := r.Change("rm-dyn").Remove(http.MethodGet, "/dyn").Apply(context.Background())
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusCommitted, rm.Status)
	assert.Equal(t, 1, rm.Removed)
	w = uid1111Serve(t, r, http.MethodGet, "/dyn")
	assert.Equal(t, http.StatusNotFound, w.Code)

	// Removing a missing pattern is a successful no-op and is reported.
	missing, err := r.ApplyRouteChange(context.Background(), &RouteChange{
		ID: "rm-missing",
		Remove: []RouteRef{
			{Method: http.MethodGet, Path: "/nope"},
			{Method: "*", Path: "/also-nope"},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusCommitted, missing.Status)
	assert.Equal(t, 0, missing.Removed)
	assert.Len(t, missing.MissingRemoves, 2)

	// RemovePath drops the pattern from every method tree.
	_, err = r.Change("add-multi").
		GET("/multi", uid1111Handler("get-multi")).
		POST("/multi", uid1111Handler("post-multi")).
		Apply(context.Background())
	require.NoError(t, err)
	rmAll, err := r.Change("rm-all").RemovePath("/multi").Apply(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, rmAll.Removed)
	assert.Empty(t, rmAll.MissingRemoves)
	assert.Equal(t, http.StatusNotFound, uid1111Serve(t, r, http.MethodGet, "/multi").Code)
	assert.Equal(t, http.StatusNotFound, uid1111Serve(t, r, http.MethodPost, "/multi").Code)
}

// TestUID1111ReplaceRouteWithinOneChange verifies remove+add of the same key
// in a single change is an atomic replacement (no self-conflict).
func TestUID1111ReplaceRouteWithinOneChange(t *testing.T) {
	r := New()
	_, err := r.ApplyRouteChange(context.Background(), &RouteChange{
		ID:  "v1",
		Add: []RouteEntry{uid1111AddEntry(http.MethodGet, "/item", uid1111Handler("v1"))},
	})
	require.NoError(t, err)

	res, err := r.ApplyRouteChange(context.Background(), &RouteChange{
		ID:     "replace-item",
		Remove: []RouteRef{{Method: http.MethodGet, Path: "/item"}},
		Add:    []RouteEntry{uid1111AddEntry(http.MethodGet, "/item", uid1111Handler("v2"))},
	})
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusCommitted, res.Status)
	assert.Equal(t, uint64(2), res.Generation)
	assert.Equal(t, 1, res.Removed)
	assert.Equal(t, 1, res.Added)

	w := uid1111Serve(t, r, http.MethodGet, "/item")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "v2", w.Body.String())
}

// TestUID1111ConcurrentChangesAndRequests is the race/consistency stress:
// distinct changes serialize into cumulative generations while readers hit
// the engine concurrently. Run under -race in CI.
func TestUID1111ConcurrentChangesAndRequests(t *testing.T) {
	r := New()
	r.GET("/base", uid1111Handler("base"))

	const writers = 24
	const readers = 8
	const readerIterations = 40

	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < readerIterations; j++ {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/base", nil))
				if w.Code != http.StatusOK || w.Body.String() != "base" {
					t.Errorf("concurrent /base request got code=%d body=%q", w.Code, w.Body.String())
					return
				}
				_ = r.CurrentRouteGeneration()
				_ = r.Routes()
				_ = r.RouteChangeEvents()
			}
		}()
	}

	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			path := fmt.Sprintf("/dyn/%d", i)
			res, err := r.ApplyRouteChange(context.Background(), &RouteChange{
				ID:  fmt.Sprintf("dyn-%d", i),
				Add: []RouteEntry{uid1111AddEntry(http.MethodGet, path, uid1111Handler("dyn"))},
			})
			if err != nil {
				t.Errorf("change %d failed: %v", i, err)
				return
			}
			if res.Status != ChangeStatusCommitted {
				t.Errorf("change %d status=%s", i, res.Status)
			}
		}(i)
	}
	wg.Wait()

	assert.Equal(t, uint64(writers), r.CurrentRouteGeneration())
	for i := 0; i < writers; i++ {
		w := uid1111Serve(t, r, http.MethodGet, fmt.Sprintf("/dyn/%d", i))
		assert.Equal(t, http.StatusOK, w.Code, "route /dyn/%d", i)
		assert.Equal(t, "dyn", w.Body.String())
	}
	assert.Len(t, r.RouteGenerations(), writers)
}

// TestUID1111LegacyBatchesRemainAtomic guards the old call style's
// all-or-nothing Multi-method registration after the validator rework.
func TestUID1111LegacyBatchesRemainAtomic(t *testing.T) {
	t.Run("Match batch aborts without residue", func(t *testing.T) {
		r := New()
		r.GET("/users/:id", uid1111Handler("id"))
		before := len(r.Routes())

		msg, panicked := uid1111RecoverPanic(func() {
			r.Match([]string{http.MethodPost, http.MethodGet}, "/users/:name", uid1111Handler("x"))
		})
		require.True(t, panicked)
		assert.Contains(t, msg, "/users/:name")
		assert.Contains(t, msg, "/users/:id")
		assert.Equal(t, before, len(r.Routes()))
		assert.Nil(t, r.trees.get(http.MethodPost), "the clean first method of the batch must not be published")
	})

	t.Run("Any batch aborts without residue", func(t *testing.T) {
		r := New()
		r.GET("/users/:id", uid1111Handler("id"))
		before := len(r.Routes())
		_, panicked := uid1111RecoverPanic(func() {
			r.Any("/users/:name", uid1111Handler("x"))
		})
		require.True(t, panicked)
		assert.Equal(t, before, len(r.Routes()))
		for _, ri := range r.Routes() {
			assert.NotEqual(t, "/users/:name", ri.Path)
		}
	})

	t.Run("duplicate methods in Match rejected", func(t *testing.T) {
		r := New()
		_, panicked := uid1111RecoverPanic(func() {
			r.Match([]string{http.MethodGet, http.MethodGet}, "/dup", uid1111Handler("x"))
		})
		require.True(t, panicked)
		assert.Empty(t, r.Routes())
	})

	t.Run("successful Any still registers every method", func(t *testing.T) {
		r := New()
		r.Any("/everything", uid1111Handler("all"))
		for _, method := range anyMethods {
			w := uid1111Serve(t, r, method, "/everything")
			assert.Equal(t, http.StatusOK, w.Code, "method %s", method)
			assert.Equal(t, "all", w.Body.String())
		}
	})
}

// TestUID1111EngineLevelChangeWithPrefix exercises GroupPrefix normalization
// on the engine-level RouteChange API.
func TestUID1111EngineLevelChangeWithPrefix(t *testing.T) {
	r := New()
	res, err := r.ApplyRouteChange(context.Background(), &RouteChange{
		ID:          "prefix-change",
		GroupPrefix: "/svc/v1",
		Add:         []RouteEntry{uid1111AddEntry(http.MethodGet, "/widgets", uid1111Handler("widgets"))},
		Remove:      []RouteRef{{Method: http.MethodGet, Path: "/old"}},
	})
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusCommitted, res.Status)
	assert.Equal(t, res.Generation, res.Version)
	w := uid1111Serve(t, r, http.MethodGet, "/svc/v1/widgets")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "widgets", w.Body.String())
}

// TestUID1111KeyAliasAndCancelRegistry covers the Key idempotency alias and
// the active-cancellation registry bookkeeping.
func TestUID1111KeyAliasAndCancelRegistry(t *testing.T) {
	r := New()

	// The Key field is accepted as the idempotency key.
	ch := &RouteChange{Key: "key-id", Add: []RouteEntry{
		uid1111AddEntry(http.MethodGet, "/k", uid1111Handler("k")),
	}}
	res1, err := r.ApplyRouteChange(context.Background(), ch)
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusCommitted, res1.Status)
	assert.Equal(t, "key-id", res1.ID)
	assert.True(t, res1.OK())

	res2, err := r.ApplyRouteChange(context.Background(), ch)
	require.NoError(t, err)
	assert.Equal(t, ChangeStatusDuplicate, res2.Status)
	assert.True(t, res2.OK())

	// Cancel registry: a registered attempt is signaled; its cleanup removes
	// the registration afterwards.
	m := r.routeMgr()
	called := make(chan struct{})
	remove := m.addActiveCancel("reg-id", func() { close(called) })
	assert.True(t, r.CancelRouteChange("reg-id"))
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("registered cancel func was not invoked")
	}
	remove()
	assert.False(t, r.CancelRouteChange("reg-id"))
	assert.False(t, r.CancelRouteChange("never-registered"))
}

// TestUID1111RealServerTrafficDuringPublish runs a real httptest server and
// hammers it while generations are published, exercising the HTTP integration
// path (not just direct ServeHTTP calls).
func TestUID1111RealServerTrafficDuringPublish(t *testing.T) {
	r := New()
	r.GET("/ping", func(c *Context) { c.String(http.StatusOK, "pong") })
	server := httptest.NewServer(r)
	defer server.Close()

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := &http.Client{Timeout: 5 * time.Second}
			for j := 0; j < 30; j++ {
				resp, err := client.Get(server.URL + "/ping")
				if err != nil {
					t.Errorf("ping request error: %v", err)
					return
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK || string(body) != "pong" {
					t.Errorf("unexpected ping response %d %q", resp.StatusCode, body)
					return
				}
			}
		}()
	}
	for i := 0; i < 10; i++ {
		_, err := r.ApplyRouteChange(context.Background(), &RouteChange{
			ID:  fmt.Sprintf("server-dyn-%d", i),
			Add: []RouteEntry{uid1111AddEntry(http.MethodGet, fmt.Sprintf("/s/%d", i), uid1111Handler("s"))},
		})
		require.NoError(t, err)
	}
	wg.Wait()

	client := &http.Client{Timeout: 5 * time.Second}
	for i := 0; i < 10; i++ {
		resp, err := client.Get(fmt.Sprintf("%s/s/%d", server.URL, i))
		require.NoError(t, err)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "s", string(body))
	}
}
