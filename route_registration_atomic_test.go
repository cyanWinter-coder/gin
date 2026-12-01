// Copyright 2026 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// atomicRegRecoverPanic runs fn and returns the recovered panic value as a string.
func atomicRegRecoverPanic(fn func()) (msg string, panicked bool) {
	defer func() {
		if rec := recover(); rec != nil {
			panicked = true
			msg = fmt.Sprint(rec)
		}
	}()
	fn()
	return "", false
}

// routeAtomicTestHandler returns a minimal non-nil handler chain for tree
// level tests that do not inspect the handler.
func routeAtomicTestHandler(_ string) HandlersChain {
	return HandlersChain{func(*Context) {}}
}

func atomicRegMustServe(t *testing.T, r http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, target, nil))
	return w
}

// TestStaticSegmentTakesPrecedenceOverParam locks the static-before-param
// resolution contract for /users/:id and /users/new regardless of the order
// in which the routes were registered.
func TestStaticSegmentTakesPrecedenceOverParam(t *testing.T) {
	orders := [][2]string{
		{"/users/:id", "/users/new"},
		{"/users/new", "/users/:id"},
	}

	for _, order := range orders {
		t.Run(strings.Join(order[:], " -> "), func(t *testing.T) {
			r := New()
			// Handlers are bound to the path pattern, not to the slot in
			// the registration order, so the assertion checks which route
			// actually won rather than which call ran first.
			routeHandlers := map[string]HandlerFunc{
				"/users/:id": func(c *Context) {
					c.String(http.StatusOK, "param:"+c.Param("id"))
				},
				"/users/new": func(c *Context) {
					c.String(http.StatusOK, "static-new")
				},
			}
			for _, p := range order {
				r.GET(p, routeHandlers[p])
			}

			w := atomicRegMustServe(t, r, http.MethodGet, "/users/new")
			assert.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, "static-new", w.Body.String(),
				"the literal segment /users/new must win over /users/:id")

			w = atomicRegMustServe(t, r, http.MethodGet, "/users/42")
			assert.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, "param:42", w.Body.String())
		})
	}
}

// TestStaticPrecedenceUnderGroup verifies the same precedence inside a group
// with a prefix, where the conflict/error paths must carry the full paths.
func TestStaticPrecedenceUnderGroup(t *testing.T) {
	r := New()
	v1 := r.Group("/api/v1")
	v1.GET("/users/:id", func(c *Context) { c.String(http.StatusOK, "param:"+c.Param("id")) })
	v1.GET("/users/new", func(c *Context) { c.String(http.StatusOK, "group-static-new") })

	w := atomicRegMustServe(t, r, http.MethodGet, "/api/v1/users/new")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "group-static-new", w.Body.String())

	w = atomicRegMustServe(t, r, http.MethodGet, "/api/v1/users/7")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "param:7", w.Body.String())
}

// TestConflictErrorNamesBothOriginalPaths ensures every conflict panic points
// at the two original registered path patterns (group prefixes included).
func TestConflictErrorNamesBothOriginalPaths(t *testing.T) {
	t.Run("different param names at same segment", func(t *testing.T) {
		r := New()
		r.GET("/users/:id", func(c *Context) {})
		msg, panicked := atomicRegRecoverPanic(func() {
			r.GET("/users/:name", func(c *Context) {})
		})
		require.True(t, panicked, "expected a conflict panic")
		assert.Contains(t, msg, "/users/:name")
		assert.Contains(t, msg, "/users/:id")
		assert.Contains(t, msg, "conflicts with existing wildcard")
	})

	t.Run("catch-all versus existing static segment", func(t *testing.T) {
		r := New()
		r.GET("/static/foo", func(c *Context) {})
		msg, panicked := atomicRegRecoverPanic(func() {
			r.GET("/static/*filepath", func(c *Context) {})
		})
		require.True(t, panicked)
		assert.Contains(t, msg, "/static/*filepath")
		assert.Contains(t, msg, "/static/foo")
		assert.Contains(t, msg, "conflicts with existing path segment")
	})

	t.Run("catch-all versus param wildcard", func(t *testing.T) {
		r := New()
		r.GET("/static/*filepath", func(c *Context) {})
		msg, panicked := atomicRegRecoverPanic(func() {
			r.GET("/static/:name", func(c *Context) {})
		})
		require.True(t, panicked)
		assert.Contains(t, msg, "/static/:name")
		assert.Contains(t, msg, "/static/*filepath")
	})

	t.Run("duplicate exact registration", func(t *testing.T) {
		r := New()
		r.GET("/users/:id", func(c *Context) {})
		msg, panicked := atomicRegRecoverPanic(func() {
			r.GET("/users/:id", func(c *Context) {})
		})
		require.True(t, panicked)
		assert.Contains(t, msg, "handlers are already registered for path '/users/:id'")
		assert.Contains(t, msg, "/users/:id")
	})

	// The historical wildcard-conflict wording and regexes must keep working
	// (the message is still a string with the legacy prefix).
	t.Run("legacy wording compatible", func(t *testing.T) {
		tree := &node{}
		for _, route := range []string{"/con:tact", "/who/are/*you", "/who/foo/hello"} {
			_, _ = atomicRegRecoverPanic(func() { tree.addRoute(route, routeAtomicTestHandler(route)) })
		}
		msg, panicked := atomicRegRecoverPanic(func() {
			tree.addRoute("/con:nection", routeAtomicTestHandler("/con:nection"))
		})
		require.True(t, panicked, "expected a wildcard conflict panic")
		pattern := regexp.MustCompile(`':nection' in new path .* conflicts with existing wildcard ':tact' in existing prefix '/con:tact'`)
		assert.True(t, pattern.MatchString(msg), "legacy message mismatch: %s", msg)
		assert.Contains(t, msg, `"/con:nection"`)
		assert.Contains(t, msg, `"/con:tact"`)
	})
}

// TestFailedRegistrationLeavesNoResidue is the core atomicity contract: a
// conflict during a registration must not publish any part of that
// registration and must leave the previously registered routes working.
func TestFailedRegistrationLeavesNoResidue(t *testing.T) {
	t.Run("single route conflict", func(t *testing.T) {
		r := New()
		r.GET("/users/:id", func(c *Context) { c.String(http.StatusOK, "id") })
		r.GET("/users/new", func(c *Context) { c.String(http.StatusOK, "new") })
		before := len(r.Routes())

		_, panicked := atomicRegRecoverPanic(func() {
			r.GET("/users/:name", func(c *Context) {})
		})
		require.True(t, panicked)
		assert.Len(t, r.Routes(), before, "failed registration must not add routes")

		w := atomicRegMustServe(t, r, http.MethodGet, "/users/new")
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "new", w.Body.String())
		w = atomicRegMustServe(t, r, http.MethodGet, "/users/1")
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "id", w.Body.String())
	})

	t.Run("match batch fails on later method", func(t *testing.T) {
		// GET tree already owns /users/:id; the batch lists the clean POST
		// method first and the conflicting GET path second.
		r := New()
		r.GET("/users/:id", func(c *Context) {})
		before := len(r.Routes())

		_, panicked := atomicRegRecoverPanic(func() {
			r.Match([]string{http.MethodPost, http.MethodGet}, "/users/:name", func(c *Context) {})
		})
		require.True(t, panicked)
		assert.Len(t, r.Routes(), before, "failed batch must publish no method routes")

		for _, ri := range r.Routes() {
			assert.NotEqual(t, "/users/:name", ri.Path, "residue route %s %s", ri.Method, ri.Path)
		}
		// The clean first method of the aborted batch must not exist.
		assert.Nil(t, r.trees.get(http.MethodPost))
	})

	t.Run("any batch after conflicting seed", func(t *testing.T) {
		r := New()
		r.GET("/users/:id", func(c *Context) {})
		before := len(r.Routes())

		_, panicked := atomicRegRecoverPanic(func() {
			r.Any("/users/:name", func(c *Context) {})
		})
		require.True(t, panicked)
		assert.Len(t, r.Routes(), before)
		for _, ri := range r.Routes() {
			assert.NotEqual(t, "/users/:name", ri.Path)
		}
	})

	t.Run("duplicate method inside match batch", func(t *testing.T) {
		r := New()
		_, panicked := atomicRegRecoverPanic(func() {
			r.Match([]string{http.MethodGet, http.MethodGet}, "/dup", func(c *Context) {})
		})
		require.True(t, panicked)
		assert.Empty(t, r.Routes(), "duplicate-method batch must be fully rejected")
	})

	t.Run("group batch conflict keeps group intact", func(t *testing.T) {
		r := New()
		v1 := r.Group("/api")
		v1.GET("/users/:id", func(c *Context) { c.String(http.StatusOK, "ok") })
		before := len(r.Routes())

		_, panicked := atomicRegRecoverPanic(func() {
			v1.Match([]string{http.MethodPost, http.MethodGet}, "/users/:name", func(c *Context) {})
		})
		require.True(t, panicked)
		assert.Len(t, r.Routes(), before)
		w := atomicRegMustServe(t, r, http.MethodGet, "/api/users/9")
		assert.Equal(t, http.StatusOK, w.Code)
	})
}

// TestMethodNotAllowedStableForDynamicRoutes verifies the stable 405 contract
// (with HandleMethodNotAllowed enabled) for the static/param pair, in both
// registration orders. The default (flag off) keeps returning 404 to preserve
// Gin's historical semantics.
func TestMethodNotAllowedStableForDynamicRoutes(t *testing.T) {
	for _, order := range [][2]string{
		{"/users/:id", "/users/new"},
		{"/users/new", "/users/:id"},
	} {
		r := New()
		r.HandleMethodNotAllowed = true
		r.GET(order[0], func(c *Context) { c.Status(http.StatusOK) })
		r.GET(order[1], func(c *Context) { c.Status(http.StatusOK) })

		for _, target := range []string{"/users/new", "/users/42"} {
			w := atomicRegMustServe(t, r, http.MethodPost, target)
			assert.Equal(t, http.StatusMethodNotAllowed, w.Code,
				"POST %s must yield stable 405 (order %v)", target, order)
			assert.Equal(t, "GET", w.Header().Get("Allow"),
				"Allow header must list the registered GET method for %s", target)
		}

		w := atomicRegMustServe(t, r, http.MethodDelete, "/users/new")
		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
		assert.Contains(t, w.Header().Get("Allow"), http.MethodGet)

		// The matching GET requests still succeed via static precedence.
		assert.Equal(t, http.StatusOK, atomicRegMustServe(t, r, http.MethodGet, "/users/new").Code)
		assert.Equal(t, http.StatusOK, atomicRegMustServe(t, r, http.MethodGet, "/users/42").Code)
	}

	// Compatibility: with the flag disabled (the default), a method mismatch
	// remains a plain 404.
	r := New()
	r.GET("/users/new", func(c *Context) {})
	w := atomicRegMustServe(t, r, http.MethodPost, "/users/new")
	assert.Equal(t, http.StatusNotFound, w.Code)
}

// TestRegistrationPreservesRedirectSemantics ensures the atomic registration
// rework does not change the existing trailing-slash and fixed-path redirects.
func TestRegistrationPreservesRedirectSemantics(t *testing.T) {
	t.Run("trailing slash redirect", func(t *testing.T) {
		r := New() // RedirectTrailingSlash defaults to true
		r.GET("/users/new", func(c *Context) { c.String(http.StatusOK, "new") })
		r.POST("/users/new", func(c *Context) { c.String(http.StatusOK, "new-post") })
		r.GET("/users/:id", func(c *Context) { c.String(http.StatusOK, "id") })

		w := atomicRegMustServe(t, r, http.MethodGet, "/users/new/")
		assert.Equal(t, http.StatusMovedPermanently, w.Code)
		assert.Equal(t, "/users/new", w.Header().Get("Location"))

		// Non-GET uses 307, and the redirect is resolved within the
		// matching method tree (POST /users/new is registered above).
		w = atomicRegMustServe(t, r, http.MethodPost, "/users/new/")
		assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
		assert.Equal(t, "/users/new", w.Header().Get("Location"))
	})

	t.Run("fixed path redirect", func(t *testing.T) {
		r := New()
		r.RedirectFixedPath = true
		r.GET("/users/new", func(c *Context) { c.String(http.StatusOK, "new") })

		w := atomicRegMustServe(t, r, http.MethodGet, "/USERS/NEW")
		assert.Equal(t, http.StatusMovedPermanently, w.Code)
		assert.Equal(t, "/users/new", w.Header().Get("Location"))
	})
}

// TestValidatorMatchesAddRoute is a compact differential check: the read-only
// validation walk must reach the same panic/no-panic verdict as running the
// real insertion on a clone of the tree. It guards the validate-first gate.
func TestValidatorMatchesAddRoute(t *testing.T) {
	seedSets := [][]string{
		{"/con:tact", "/who/are/*you", "/who/foo/hello"},
		{"/cmd/:tool/:sub", "/cmd/vet", "/foo/bar", "/foo/:name"},
		{"/src/*filepath", "/src1/", "/src1/*filepath", "/search/:query",
			"/users/:id", "/users/new", "/static/*filepath", "/static/foo"},
	}
	candidates := []string{
		"/who/are/foo", "/who/are/foo/bar", "/con:nection", "/foo/:names",
		"/cmd/*path", "/cmd/:badvar", "/src/:file", "/src/static.json",
		"/src/*filepathx", "/src/", "/src/foo/bar", "/users/:name",
		"/static/:name", "/static/foo/bar", "/foo/x*zy", "/users/:id/settings",
		"/a/:b/:c", "/a/:b", "/a/:b/*x", `/bad\escape`, `/ok/\::x`,
	}

	for si, seeds := range seedSets {
		base := &node{}
		for _, seed := range seeds {
			_, _ = atomicRegRecoverPanic(func() { base.addRoute(seed, routeAtomicTestHandler(seed)) })
		}
		for _, candidate := range candidates {
			_, validatorPanic := atomicRegRecoverPanic(func() { base.validateRoute(candidate) })
			staged := base.clone()
			_, realPanic := atomicRegRecoverPanic(func() { staged.addRoute(candidate, routeAtomicTestHandler(candidate)) })
			assert.Equalf(t, realPanic, validatorPanic,
				"seedSet=%d candidate=%q validator/insert verdict mismatch", si, candidate)
		}
	}
}
