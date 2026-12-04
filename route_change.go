// Copyright 2026 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// This file implements generation-published, atomic group route changes.
//
// The historical registration path (RouterGroup.GET/POST/... and
// Engine.addRoute) mutates the live method trees in place and is meant for
// startup-time configuration. The APIs in this file add the dynamic,
// concurrency-safe counterpart: a RouteChange is fully validated and staged
// on a private routing table first, and only becomes visible through a single
// atomic pointer swap as a new RouteView (a routing generation).
//
// Request pinning is handled by Engine.ServeHTTP: each request resolves the
// current RouteView once and stores it on its Context, so the whole dispatch
// walks one complete generation. New requests observe either the previous
// complete view or the newly published complete view; failed, canceled or
// duplicate submissions never replace the confirmed view.
//
// Every submitted change carries an idempotency key (RouteChange.ID). A
// repeated submission of the same confirmed change returns the original
// generation with ChangeStatusDuplicate instead of applying twice. Terminal
// outcomes are kept in an in-memory ledger so a caller that lost the response
// can recover the result with Engine.RouteChangeResult.

// ChangeStatus is the distinguishable lifecycle outcome of a submitted
// RouteChange.
type ChangeStatus string

const (
	// ChangeStatusCommitted means the change was validated, staged and
	// published as a new visible generation.
	ChangeStatusCommitted ChangeStatus = "committed"

	// ChangeStatusDuplicate means an identical change (same idempotency key
	// or same content fingerprint) was already committed; the confirmed
	// generation is returned without applying the change again.
	ChangeStatusDuplicate ChangeStatus = "duplicate"

	// ChangeStatusCanceled means the context was canceled (or
	// Engine.CancelRouteChange was invoked) before the change was published.
	// The confirmed routing table is untouched and the same change can be
	// resubmitted.
	ChangeStatusCanceled ChangeStatus = "canceled"

	// ChangeStatusFailed means parameter/path validation or tree conflict
	// detection rejected the change. The old generation stays fully usable
	// and the returned *RouteConflictError names the conflicting sources.
	ChangeStatusFailed ChangeStatus = "failed"
)

// Alternative status names kept as discoverable aliases for callers that
// prefer the "state"/"result" vocabulary.
const (
	ChangeStateCommitted ChangeStatus = ChangeStatusCommitted
	ChangeStateDuplicate ChangeStatus = ChangeStatusDuplicate
	ChangeStateCanceled  ChangeStatus = ChangeStatusCanceled
	ChangeStateFailed    ChangeStatus = ChangeStatusFailed

	// ChangeStatusSuccess/OK/Applied/Succeeded all name the committed state.
	ChangeStatusSuccess   ChangeStatus = ChangeStatusCommitted
	ChangeStatusOK        ChangeStatus = ChangeStatusCommitted
	ChangeStatusApplied   ChangeStatus = ChangeStatusCommitted
	ChangeStatusSucceeded ChangeStatus = ChangeStatusCommitted

	// ChangeStatusCancelled is the British-spelling alias for Canceled.
	ChangeStatusCancelled ChangeStatus = ChangeStatusCanceled

	// ChangeStatusError is an alias for Failed.
	ChangeStatusError ChangeStatus = ChangeStatusFailed
)

// Sentinel errors for route changes. Use errors.Is to distinguish the
// failure class; *RouteConflictError additionally carries the conflict source.
var (
	// ErrRouteChangeInvalid wraps parameter/path/handler validation failures.
	ErrRouteChangeInvalid = errors.New("gin: invalid route change")

	// ErrRouteChangeConflict wraps route-tree conflicts detected while
	// staging a change. The concrete error is *RouteConflictError.
	ErrRouteChangeConflict = errors.New("gin: route change conflicts with the current routing table")

	// ErrRouteChangeCanceled wraps cancellation of a change before publish.
	ErrRouteChangeCanceled = errors.New("gin: route change was canceled before publication")

	// ErrRouteChangeDuplicate is provided for callers that model a repeated
	// submission as an error. The default Apply path instead reports the
	// duplicate through ChangeResult.Status == ChangeStatusDuplicate with a
	// nil error, because idempotent retry is a successful outcome.
	ErrRouteChangeDuplicate = errors.New("gin: duplicate route change")
)

// Error aliases covering the common naming variants for the same failure
// classes.
var (
	ErrInvalidRouteChange = ErrRouteChangeInvalid
	ErrChangeConflict     = ErrRouteChangeConflict
	ErrChangeCanceled     = ErrRouteChangeCanceled
)

// RouteRef identifies a route by its HTTP method and registered path
// pattern. An empty method (or the wildcard "*") matches every method tree
// that owns the path pattern; this is used by removals.
type RouteRef struct {
	Method string
	Path   string
}

// RouteEntry is one route to add as part of a RouteChange. Path is the full
// absolute path pattern (including the group prefix); the group-scoped
// GroupChange builder resolves relative paths and combines middleware for
// you. Handlers must be the already-combined chain (group middleware first,
// the final route handler last), exactly as RouterGroup.handle produces.
type RouteEntry struct {
	Method   string
	Path     string
	Handlers HandlersChain
}

// RouteChange is one atomic group mutation: a set of routes to add (or
// replace) and a set of routes to remove. The whole change is validated and
// staged before it is published as one generation.
type RouteChange struct {
	// ID is the stable idempotency key. Re-submitting a change with the
	// same ID after it has committed returns ChangeStatusDuplicate and the
	// original generation. A failed or canceled attempt does not occupy
	// the key: resubmitting the same ID retries the change and may commit.
	// Empty IDs are assigned a process-unique key; identical content is
	// still deduplicated by its fingerprint.
	ID string

	// Key is an alias for ID, provided for callers that prefer the
	// "idempotency key" vocabulary. ID takes precedence when both are set.
	Key string

	// GroupPrefix is optionally prepended to every Add.Path and Remove.Path
	// that is not already rooted. It is convenience for engine-level
	// changes; the RouterGroup.Change builder always resolves absolute
	// paths itself and leaves this empty.
	GroupPrefix string

	// Add lists the routes to publish in this change. An entry whose
	// (Method, Path) already exists in the confirmed table (and is not
	// removed by the same change) is a conflict.
	Add []RouteEntry

	// Remove lists routes to delete before the additions are staged.
	// Removing a pattern that does not exist is a no-op (removal is
	// idempotent) and is reported in ChangeResult.MissingRemoves.
	Remove []RouteRef

	// Reason is an optional human-readable audit note. It never affects
	// routing.
	Reason string
}

// RouteConflictError describes a rejected route change and points at both
// sides of the collision so the source can be located without reproducing
// the tree walk.
type RouteConflictError struct {
	// ChangeID is the idempotency key of the rejected change.
	ChangeID string

	// Method and Path are the route the change was trying to publish when
	// the conflict was detected.
	Method string
	Path   string

	// NewPath is the original pattern of the conflicting new route
	// (usually equal to Path).
	NewPath string

	// ExistingMethod and ExistingPath identify the route already present
	// in the staged table that collided. ExistingPath is best-effort and
	// may be empty for structural conflicts.
	ExistingMethod string
	ExistingPath   string

	// LegacyMessage is the unchanged historical tree panic wording, kept
	// as the human-readable core and for log/parser compatibility.
	LegacyMessage string
}

// Error implements the error interface.
func (e *RouteConflictError) Error() string {
	var b strings.Builder
	b.WriteString("gin: route change conflict")
	if e.ChangeID != "" {
		b.WriteString(" (change ")
		b.WriteString(e.ChangeID)
		b.WriteString(")")
	}
	if e.Method != "" || e.Path != "" {
		b.WriteString(": new route ")
		b.WriteString(e.Method)
		b.WriteByte(' ')
		b.WriteString(e.Path)
	}
	b.WriteString(": ")
	b.WriteString(e.LegacyMessage)
	if e.ExistingPath != "" {
		b.WriteString(" [conflicting source: ")
		if e.ExistingMethod != "" {
			b.WriteString(e.ExistingMethod)
			b.WriteByte(' ')
		}
		b.WriteString(e.ExistingPath)
		b.WriteByte(']')
	}
	return b.String()
}

// Unwrap makes errors.Is(err, ErrRouteChangeConflict) succeed.
func (e *RouteConflictError) Unwrap() error { return ErrRouteChangeConflict }

// ChangeResult is the distinguishable, recoverable outcome of submitting a
// RouteChange. It is returned both from ApplyRouteChange and from the
// RouteChangeResult ledger lookup.
type ChangeResult struct {
	// ID is the idempotency key the result belongs to (the generated key if
	// RouteChange.ID was empty).
	ID string

	// Status is the outcome class.
	Status ChangeStatus

	// Generation is the routing generation visible after the outcome. It
	// is the newly published number for Committed, the original committed
	// generation for Duplicate, and the currently confirmed generation
	// for Canceled/Failed. Generation 0 is the initial table built from the
	// historical registration calls.
	Generation uint64

	// Version is an alias for Generation, for callers that use the
	// "route version" vocabulary.
	Version uint64

	// PreviousGeneration is the generation that was current before a
	// committed change.
	PreviousGeneration uint64

	// Attempt is the 1-based submission attempt for this ID. A failed or
	// canceled attempt can be retried with the same ID and increments it.
	Attempt int

	// Added and Removed count the operations actually applied.
	Added   int
	Removed int

	// MissingRemoves lists removal refs that matched no route.
	MissingRemoves []RouteRef

	// RouteCount is the number of routes in the generation after a
	// committed (or duplicated) change.
	RouteCount int

	// Duplicate is true when Status == ChangeStatusDuplicate.
	Duplicate bool

	// DuplicateOf is the ID of the originally committed change when this
	// result is a content- or key-level duplicate with a different ID.
	DuplicateOf string

	// Fingerprint is the normalized content fingerprint of the change.
	Fingerprint string

	// Conflict carries the structured conflict source for Failed results.
	Conflict *RouteConflictError

	// Message carries the validation or cancellation reason for non-success
	// outcomes.
	Message string

	// CreatedAt is when the submission started.
	CreatedAt time.Time

	// CommittedAt is when the generation became visible (zero for
	// Canceled/Failed).
	CommittedAt time.Time
}

// Committed reports whether the change produced (or reused) a confirmed
// generation. Both Committed and Duplicate are successful, idempotent
// outcomes.
func (r *ChangeResult) Committed() bool {
	return r != nil && (r.Status == ChangeStatusCommitted || r.Status == ChangeStatusDuplicate)
}

// OK reports whether the submission ended in a confirmed generation
// (committed or deduplicated). It is the boolean shorthand for Committed.
func (r *ChangeResult) OK() bool { return r.Committed() }

// IsDuplicate reports whether the submission was deduplicated.
func (r *ChangeResult) IsDuplicate() bool { return r != nil && r.Status == ChangeStatusDuplicate }

// IsCanceled reports whether the submission was canceled before publish.
func (r *ChangeResult) IsCanceled() bool { return r != nil && r.Status == ChangeStatusCanceled }

// IsFailed reports whether validation or conflict detection rejected it.
func (r *ChangeResult) IsFailed() bool { return r != nil && r.Status == ChangeStatusFailed }

// GenerationInfo is the immutable metadata recorded for every published
// generation. It does not retain the tree itself; published views are kept
// alive by the requests that pinned them and by the engine's current pointer.
type GenerationInfo struct {
	Number      uint64
	ChangeID    string
	RouteCount  int
	CommittedAt time.Time
	Reason      string
}

// RouteView is an immutable, complete routing table for one published
// generation. The trees and route inventory are never mutated after the view
// is published; requests pin their own *RouteView for their whole dispatch.
type RouteView struct {
	generation  uint64
	changeID    string
	reason      string
	trees       methodTrees
	routes      []routeRegistration
	maxParams   uint16
	maxSections uint16
	committedAt time.Time
}

// Generation returns the view's generation number (0 for the legacy table).
func (v *RouteView) Generation() uint64 {
	if v == nil {
		return 0
	}
	return v.generation
}

// ChangeID returns the idempotency key of the change that published the view.
func (v *RouteView) ChangeID() string {
	if v == nil {
		return ""
	}
	return v.changeID
}

// Reason returns the audit note supplied with the publishing change.
func (v *RouteView) Reason() string {
	if v == nil {
		return ""
	}
	return v.reason
}

// CommittedAt returns when the view was published.
func (v *RouteView) CommittedAt() time.Time {
	if v == nil {
		return time.Time{}
	}
	return v.committedAt
}

// RouteCount returns the number of registered routes in the view.
func (v *RouteView) RouteCount() int {
	if v == nil {
		return 0
	}
	return len(v.routes)
}

// Routes returns the route infos of the view, using the same traversal as
// Engine.Routes.
func (v *RouteView) Routes() RoutesInfo {
	if v == nil {
		return nil
	}
	var routes RoutesInfo
	for _, tree := range v.trees {
		routes = iterate("", tree.method, routes, tree.root)
	}
	return routes
}

// routeChangeRecord is the ledger entry for one idempotency key.
type routeChangeRecord struct {
	result      *ChangeResult
	fingerprint string
	committed   bool
}

// routeManager serializes change submissions, holds the atomic current view
// pointer and maintains the recoverable change ledger.
type routeManager struct {
	engine *Engine

	// current is the latest published immutable view. Nil means generation 0
	// (the historical mutable engine.trees), which the change API never
	// mutates after construction.
	current atomic.Pointer[RouteView]

	// applyMu serializes the validate→stage→commit pipeline so concurrent
	// submissions build on a consistent confirmed view and generations
	// are published in submission order.
	applyMu sync.Mutex

	// ledgerMu guards records, fpToCommitted, events and generations.
	ledgerMu      sync.RWMutex
	records       map[string]*routeChangeRecord
	fpToCommitted map[string]string
	events        []*ChangeResult
	generations   []GenerationInfo
	idSeq         atomic.Uint64
	genSeq        atomic.Uint64

	// activeMu guards activeCancels; it is separate from applyMu so
	// CancelRouteChange can signal an in-flight submission without waiting
	// for the serialized pipeline. Multiple attempts may share an ID
	// (concurrent submissions), so each ID maps to a token-keyed set of
	// live cancellation funcs.
	activeMu      sync.Mutex
	activeCancels map[string]map[uint64]context.CancelFunc
	activeSeq     atomic.Uint64
}

func newRouteManager(engine *Engine) *routeManager {
	return &routeManager{
		engine:        engine,
		records:       make(map[string]*routeChangeRecord),
		fpToCommitted: make(map[string]string),
		activeCancels: make(map[string]map[uint64]context.CancelFunc),
	}
}

// routeMgr returns the manager, lazily creating one for a zero-value Engine.
// Engines created with New/Default always have one.
func (engine *Engine) routeMgr() *routeManager {
	if engine.routeManager == nil {
		engine.routeManager = newRouteManager(engine)
	}
	return engine.routeManager
}

// CurrentRouteView returns the latest published view, or nil when no
// generation change has been published yet (callers then use the historical
// engine.trees via Engine.activeTrees).
func (engine *Engine) CurrentRouteView() *RouteView {
	return engine.routeMgr().current.Load()
}

// CurrentRouteGeneration returns the number of the currently visible
// generation. Generation 0 is the initial table built through the historical
// registration API.
func (engine *Engine) CurrentRouteGeneration() uint64 {
	if v := engine.routeMgr().current.Load(); v != nil {
		return v.generation
	}
	return 0
}

// CurrentGeneration is an alias for CurrentRouteGeneration.
func (engine *Engine) CurrentGeneration() uint64 { return engine.CurrentRouteGeneration() }

// RouteGenerations returns metadata for every published generation in
// publication order, starting with generation 1.
func (engine *Engine) RouteGenerations() []GenerationInfo {
	m := engine.routeMgr()
	m.ledgerMu.RLock()
	defer m.ledgerMu.RUnlock()
	out := make([]GenerationInfo, len(m.generations))
	copy(out, m.generations)
	return out
}

// RouteChangeResult recovers the terminal result of a submitted change by
// its idempotency key. The boolean is false when no submission with that ID
// is known. A failed or canceled record remains queryable so callers can
// inspect the reason and retry.
func (engine *Engine) RouteChangeResult(id string) (*ChangeResult, bool) {
	m := engine.routeMgr()
	m.ledgerMu.RLock()
	defer m.ledgerMu.RUnlock()
	rec, ok := m.records[id]
	if !ok || rec.result == nil {
		return nil, false
	}
	cp := *rec.result
	return &cp, true
}

// RouteChangeStatus returns the status of a known change ID, or "" when
// unknown.
func (engine *Engine) RouteChangeStatus(id string) ChangeStatus {
	res, ok := engine.RouteChangeResult(id)
	if !ok {
		return ""
	}
	return res.Status
}

// RouteChangeEvents returns a copy of the outcome ledger (all terminal
// submissions in chronological order), useful for audit and recovery.
func (engine *Engine) RouteChangeEvents() []*ChangeResult {
	m := engine.routeMgr()
	m.ledgerMu.RLock()
	defer m.ledgerMu.RUnlock()
	out := make([]*ChangeResult, len(m.events))
	for i, ev := range m.events {
		cp := *ev
		out[i] = &cp
	}
	return out
}

// CancelRouteChange requests cancellation of an in-flight submission with the
// given ID. It returns true when an active attempt was found and signaled.
// Cancellation is cooperative at the validation/build checkpoints; a change
// that has already passed its commit point is unaffected (its result is
// Committed).
func (engine *Engine) CancelRouteChange(id string) bool {
	m := engine.routeMgr()
	m.activeMu.Lock()
	attempts := m.activeCancels[id]
	cancels := make([]context.CancelFunc, 0, len(attempts))
	for _, cancel := range attempts {
		cancels = append(cancels, cancel)
	}
	m.activeMu.Unlock()
	if len(cancels) == 0 {
		return false
	}
	for _, cancel := range cancels {
		cancel()
	}
	return true
}

// addActiveCancel registers an attempt's cancellation func under a unique
// token and returns a cleanup that removes exactly that registration.
func (m *routeManager) addActiveCancel(id string, cancel context.CancelFunc) func() {
	token := m.activeSeq.Add(1)
	m.activeMu.Lock()
	set := m.activeCancels[id]
	if set == nil {
		set = make(map[uint64]context.CancelFunc)
		m.activeCancels[id] = set
	}
	set[token] = cancel
	m.activeMu.Unlock()
	return func() {
		m.activeMu.Lock()
		if set := m.activeCancels[id]; set != nil {
			delete(set, token)
			if len(set) == 0 {
				delete(m.activeCancels, id)
			}
		}
		m.activeMu.Unlock()
	}
}

// ApplyRouteChange validates, stages and atomically publishes one group
// change. It is synchronous: when it returns, the outcome is confirmed in
// the ledger and (for Committed/Duplicate) visible to new requests.
//
// The returned *ChangeResult is always non-nil; the returned error is non-nil
// exactly for Failed (*RouteConflictError or an ErrRouteChangeInvalid wrap)
// and Canceled (an errors.Join of ErrRouteChangeCanceled and the context
// cause). Duplicate submissions return a nil error with
// ChangeResult.Status == ChangeStatusDuplicate.
func (engine *Engine) ApplyRouteChange(ctx context.Context, change *RouteChange) (*ChangeResult, error) {
	return engine.routeMgr().apply(ctx, change)
}

// SubmitRouteChange is the explicit submission entry point and behaves
// exactly like ApplyRouteChange; the two names cover the common
// submit/apply vocabulary.
func (engine *Engine) SubmitRouteChange(ctx context.Context, change *RouteChange) (*ChangeResult, error) {
	return engine.routeMgr().apply(ctx, change)
}

// CommitRouteChange is another alias for ApplyRouteChange.
func (engine *Engine) CommitRouteChange(ctx context.Context, change *RouteChange) (*ChangeResult, error) {
	return engine.routeMgr().apply(ctx, change)
}

// ApplyGroupChange is an alias for ApplyRouteChange, emphasizing that the
// change mutates one or more route groups (the RouteChange carries absolute
// paths or a GroupPrefix).
func (engine *Engine) ApplyGroupChange(ctx context.Context, change *RouteChange) (*ChangeResult, error) {
	return engine.routeMgr().apply(ctx, change)
}

// Apply is the group-builder entry point; see GroupChange.Apply.
func (gc *GroupChange) Apply(ctx context.Context) (*ChangeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return gc.engine.ApplyRouteChange(ctx, &gc.change)
}

func (m *routeManager) apply(parent context.Context, ch *RouteChange) (result *ChangeResult, retErr error) {
	if parent == nil {
		parent = context.Background()
	}
	if ch == nil {
		err := fmt.Errorf("%w: change is nil", ErrRouteChangeInvalid)
		return &ChangeResult{Status: ChangeStatusFailed, Message: err.Error(), CreatedAt: time.Now()}, err
	}

	startedAt := time.Now()
	id := strings.TrimSpace(ch.ID)
	if id == "" {
		id = strings.TrimSpace(ch.Key)
	}
	if id == "" {
		id = fmt.Sprintf("gin-change-%d-%d", time.Now().UnixNano(), m.idSeq.Add(1))
	}

	// Derive a cancellable attempt context so Engine.CancelRouteChange can
	// signal this synchronous pipeline from another goroutine.
	actx, cancelAttempt := context.WithCancel(parent)
	removeActive := m.addActiveCancel(id, cancelAttempt)
	defer func() {
		removeActive()
		cancelAttempt()
	}()

	// Checkpoint before any work: an already-canceled submission is a
	// distinguishable, recoverable Canceled result.
	if err := actx.Err(); err != nil {
		return m.finishCanceled(id, ch, startedAt, 0, err)
	}

	m.applyMu.Lock()
	defer m.applyMu.Unlock()

	if err := actx.Err(); err != nil {
		return m.finishCanceled(id, ch, startedAt, m.attemptNumber(id), err)
	}

	// Idempotency fast paths against the confirmed ledger.
	m.ledgerMu.RLock()
	if rec, ok := m.records[id]; ok && rec.committed && rec.result != nil {
		original := rec.result
		fp := rec.fingerprint
		m.ledgerMu.RUnlock()
		return m.duplicateResult(id, original, fp, startedAt), nil
	}
	if fp := normalizedFingerprint(ch, ch.GroupPrefix); fp != "" {
		if originalID, ok := m.fpToCommitted[fp]; ok {
			if rec, ok := m.records[originalID]; ok && rec.committed && rec.result != nil {
				m.ledgerMu.RUnlock()
				return m.duplicateResult(id, rec.result, fp, startedAt), nil
			}
		}
	}
	m.ledgerMu.RUnlock()

	attempt := m.nextAttempt(id)

	// Phase 1a: pure parameter/path/handler validation.
	if verr := validateRouteChange(ch); verr != nil {
		return m.finishFailed(id, ch, attempt, startedAt, verr)
	}

	// Normalize every operation to absolute (method, path) keys.
	adds, removes, nerr := m.normalize(ch)
	if nerr != nil {
		return m.finishFailed(id, ch, attempt, startedAt, nerr)
	}

	// Phase 1b: stage the complete candidate on a private table. This is the
	// conflict/path validation gate: construction runs the real addRoute
	// algorithm over the full desired set, and every panic is converted to
	// a structured conflict error. The confirmed view is not touched until
	// Phase 2's atomic pointer store.
	view, missingRemoves, removedCount, buildErr := m.buildCandidate(actx, ch, adds, removes, id)
	if buildErr != nil {
		if errors.Is(buildErr, context.Canceled) || errors.Is(buildErr, context.DeadlineExceeded) {
			return m.finishCanceled(id, ch, startedAt, attempt, buildErr)
		}
		return m.finishFailed(id, ch, attempt, startedAt, buildErr)
	}

	// Phase 2: atomic publication of the complete new generation.
	gen := m.genSeq.Add(1)
	view.generation = gen
	view.changeID = id
	view.reason = ch.Reason
	view.committedAt = time.Now()
	m.current.Store(view)

	res := &ChangeResult{
		ID:                 id,
		Status:             ChangeStatusCommitted,
		Generation:         gen,
		Version:            gen,
		PreviousGeneration: gen - 1,
		Attempt:            attempt,
		Added:              len(adds),
		Removed:            removedCount,
		MissingRemoves:     missingRemoves,
		RouteCount:         len(view.routes),
		Fingerprint:        normalizedFingerprint(ch, ch.GroupPrefix),
		CreatedAt:          startedAt,
		CommittedAt:        view.committedAt,
	}

	m.ledgerMu.Lock()
	m.records[id] = &routeChangeRecord{result: res, fingerprint: res.Fingerprint, committed: true}
	m.fpToCommitted[res.Fingerprint] = id
	m.events = append(m.events, res)
	m.generations = append(m.generations, GenerationInfo{
		Number:      gen,
		ChangeID:    id,
		RouteCount:  res.RouteCount,
		CommittedAt: res.CommittedAt,
		Reason:      ch.Reason,
	})
	m.ledgerMu.Unlock()

	m.engine.bumpRouteLimits(view.maxParams, view.maxSections)

	// Mirror the historical registration debug output for the added routes.
	for _, r := range adds {
		debugPrintRoute(r.method, r.path, r.handlers)
	}

	return res, nil
}

// attemptNumber returns the current attempt count for an ID (0 for unknown).
func (m *routeManager) attemptNumber(id string) int {
	m.ledgerMu.RLock()
	defer m.ledgerMu.RUnlock()
	if rec, ok := m.records[id]; ok && rec.result != nil {
		return rec.result.Attempt
	}
	return 0
}

// nextAttempt increments and returns the attempt number for an ID.
func (m *routeManager) nextAttempt(id string) int {
	m.ledgerMu.Lock()
	defer m.ledgerMu.Unlock()
	if rec, ok := m.records[id]; ok && rec.result != nil {
		return rec.result.Attempt + 1
	}
	return 1
}

func (m *routeManager) duplicateResult(submittedID string, original *ChangeResult, fp string, startedAt time.Time) *ChangeResult {
	cp := *original
	cp.ID = submittedID
	cp.Status = ChangeStatusDuplicate
	cp.Duplicate = true
	cp.DuplicateOf = original.ID
	cp.Fingerprint = fp
	cp.CreatedAt = startedAt
	return &cp
}

func canceledOutcome(id string, attempt int, startedAt time.Time, cause error, currentGen uint64) *ChangeResult {
	msg := ErrRouteChangeCanceled.Error()
	if cause != nil && cause.Error() != "" {
		msg = ErrRouteChangeCanceled.Error() + ": " + cause.Error()
	}
	return &ChangeResult{
		ID:         id,
		Status:     ChangeStatusCanceled,
		Generation: currentGen,
		Version:    currentGen,
		Attempt:    attempt,
		Message:    msg,
		CreatedAt:  startedAt,
	}
}

// currentGeneration reports the still-confirmed generation without taking
// the apply lock (the atomic pointer is safe to load concurrently).
func (m *routeManager) currentGeneration() uint64 {
	if v := m.current.Load(); v != nil {
		return v.generation
	}
	return 0
}

func (m *routeManager) finishCanceled(id string, ch *RouteChange, startedAt time.Time, attempt int, cause error) (*ChangeResult, error) {
	res := canceledOutcome(id, attempt, startedAt, cause, m.currentGeneration())
	m.recordTerminal(res)
	joined := errors.Join(ErrRouteChangeCanceled, cause)
	return res, joined
}

func (m *routeManager) finishFailed(id string, ch *RouteChange, attempt int, startedAt time.Time, cause error) (*ChangeResult, error) {
	res := &ChangeResult{
		ID:         id,
		Status:     ChangeStatusFailed,
		Generation: m.currentGeneration(),
		Version:    m.currentGeneration(),
		Attempt:    attempt,
		CreatedAt:  startedAt,
		Message:    cause.Error(),
	}
	var conflict *RouteConflictError
	if errors.As(cause, &conflict) {
		res.Conflict = conflict
	}
	m.recordTerminal(res)
	return res, cause
}

// recordTerminal stores a failed/canceled outcome in the ledger. A later
// successful submission with the same ID replaces the record as the
// confirmed one; the event log retains every attempt.
func (m *routeManager) recordTerminal(res *ChangeResult) {
	m.ledgerMu.Lock()
	defer m.ledgerMu.Unlock()
	rec, ok := m.records[res.ID]
	if !ok {
		rec = &routeChangeRecord{}
		m.records[res.ID] = rec
	}
	rec.result = res
	rec.committed = false
	m.events = append(m.events, res)
}

// validateRouteChange performs the parameter/path/handler checks that do
// not require touching a tree. Tree-level conflicts are detected while
// staging.
func validateRouteChange(ch *RouteChange) error {
	for i, entry := range ch.Add {
		if strings.TrimSpace(entry.Method) == "" {
			return fmt.Errorf("%w: add[%d] has empty HTTP method", ErrRouteChangeInvalid, i)
		}
		if !regEnLetter.MatchString(entry.Method) {
			return fmt.Errorf("%w: add[%d] HTTP method %q is not valid (uppercase ASCII letters only)",
				ErrRouteChangeInvalid, i, entry.Method)
		}
		if entry.Path == "" || entry.Path[0] != '/' {
			return fmt.Errorf("%w: add[%d] path %q must begin with '/'", ErrRouteChangeInvalid, i, entry.Path)
		}
		if len(entry.Handlers) == 0 {
			return fmt.Errorf("%w: add[%d] %s %s has no handlers", ErrRouteChangeInvalid, i, entry.Method, entry.Path)
		}
		if err := validateWildcardSyntax(entry.Path, fmt.Sprintf("add[%d]", i)); err != nil {
			return err
		}
	}
	for i, ref := range ch.Remove {
		if ref.Method != "" && ref.Method != "*" && !regEnLetter.MatchString(ref.Method) {
			return fmt.Errorf("%w: remove[%d] HTTP method %q is not valid", ErrRouteChangeInvalid, i, ref.Method)
		}
		if ref.Path == "" || ref.Path[0] != '/' {
			return fmt.Errorf("%w: remove[%d] path %q must begin with '/'", ErrRouteChangeInvalid, i, ref.Path)
		}
		if err := validateWildcardSyntax(ref.Path, fmt.Sprintf("remove[%d]", i)); err != nil {
			return err
		}
	}
	return nil
}

// validateWildcardSyntax runs the same wildcard parsing as tree insertion and
// converts its panics into validation errors.
func validateWildcardSyntax(path, where string) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("%w: %s invalid path %q: %v", ErrRouteChangeInvalid, where, path, rec)
		}
	}()
	_, _, _ = findWildcard(path)
	return nil
}

// normalize resolves the group prefix and returns the absolute add/remove
// keys. It does not mutate the caller's change.
func (m *routeManager) normalize(ch *RouteChange) (adds []routeRegistration, removes []RouteRef, err error) {
	adds = make([]routeRegistration, 0, len(ch.Add))
	for i, entry := range ch.Add {
		path := entry.Path
		if ch.GroupPrefix != "" {
			path = joinPaths(ch.GroupPrefix, entry.Path)
		}
		if path == "" || path[0] != '/' {
			return nil, nil, fmt.Errorf("%w: add[%d] resolved path %q must begin with '/'",
				ErrRouteChangeInvalid, i, path)
		}
		adds = append(adds, routeRegistration{
			method:   entry.Method,
			path:     path,
			handlers: entry.Handlers,
		})
	}
	removes = make([]RouteRef, 0, len(ch.Remove))
	for i, ref := range ch.Remove {
		path := ref.Path
		if ch.GroupPrefix != "" {
			path = joinPaths(ch.GroupPrefix, ref.Path)
		}
		if path == "" || path[0] != '/' {
			return nil, nil, fmt.Errorf("%w: remove[%d] resolved path %q must begin with '/'",
				ErrRouteChangeInvalid, i, path)
		}
		removes = append(removes, RouteRef{Method: ref.Method, Path: path})
	}
	return adds, removes, nil
}

// collectRouteRegistrations flattens a method tree table into the canonical
// (method, path, full handler chain) inventory. Every node carrying handlers
// is a registered route; node.handlers is the complete combined chain.
func collectRouteRegistrations(trees methodTrees) []routeRegistration {
	var routes []routeRegistration
	var walk func(method string, n *node)
	walk = func(method string, n *node) {
		if n == nil {
			return
		}
		if len(n.handlers) > 0 && n.fullPath != "" {
			routes = append(routes, routeRegistration{
				method:   method,
				path:     n.fullPath,
				handlers: n.handlers,
			})
		}
		for _, child := range n.children {
			walk(method, child)
		}
	}
	for _, tree := range trees {
		walk(tree.method, tree.root)
	}
	return routes
}

// buildCandidate constructs the complete desired table for the change on a
// private set of trees. It returns the candidate view, the removal refs that
// matched, and the number of routes removed. Any insertion conflict aborts
// the build with a *RouteConflictError; the caller discards the private
// trees and the confirmed view is untouched.
func (m *routeManager) buildCandidate(ctx context.Context, ch *RouteChange, adds []routeRegistration, removes []RouteRef, changeID string) (*RouteView, []RouteRef, int, error) {
	// Baseline inventory: the current published view's canonical routes, or
	// the historical engine trees for generation 0. Running the legacy
	// escape normalization once makes generation-0 collection see exactly
	// the paths the first ServeHTTP would normalize.
	if m.current.Load() == nil {
		m.engine.routeTreesUpdated.Do(m.engine.updateRouteTrees)
	}
	var base []routeRegistration
	if cur := m.current.Load(); cur != nil {
		base = append([]routeRegistration(nil), cur.routes...)
	} else {
		base = collectRouteRegistrations(m.engine.trees)
	}

	removeAllMethods := make(map[string]bool) // path -> remove for every method
	removeKeys := make(map[RouteRef]bool)
	for _, ref := range removes {
		if ref.Method == "" || ref.Method == "*" {
			removeAllMethods[ref.Path] = true
		} else {
			removeKeys[ref] = true
		}
	}

	desired := make([]routeRegistration, 0, len(base)+len(adds))
	removedCount := 0
	matchedRemoves := make(map[RouteRef]bool)
	matchedAllPaths := make(map[string]bool)
	for _, r := range base {
		drop := removeAllMethods[r.path] || removeKeys[RouteRef{Method: r.method, Path: r.path}]
		if drop {
			removedCount++
			if removeAllMethods[r.path] {
				matchedAllPaths[r.path] = true
			}
			matchedRemoves[RouteRef{Method: r.method, Path: r.path}] = true
			continue
		}
		desired = append(desired, r)
	}

	// Report removal refs that matched nothing (idempotent no-op removals).
	missing := make([]RouteRef, 0)
	for _, ref := range removes {
		if ref.Method == "" || ref.Method == "*" {
			if !matchedAllPaths[ref.Path] {
				missing = append(missing, ref)
			}
			continue
		}
		if !matchedRemoves[ref] {
			missing = append(missing, ref)
		}
	}

	// Detect duplicate keys among the desired baseline and the additions
	// (including two additions with the same key in one change).
	existingKeys := make(map[RouteRef]struct{}, len(desired))
	for _, r := range desired {
		existingKeys[RouteRef{Method: r.method, Path: r.path}] = struct{}{}
	}
	for _, add := range adds {
		key := RouteRef{Method: add.method, Path: add.path}
		if _, dup := existingKeys[key]; dup {
			return nil, missing, removedCount, &RouteConflictError{
				ChangeID:      changeID,
				Method:        add.method,
				Path:          add.path,
				NewPath:       add.path,
				ExistingPath:  add.path,
				LegacyMessage: "handlers are already registered for path '" + add.path + "'",
			}
		}
		existingKeys[key] = struct{}{}
	}

	// Build the candidate trees with the real insertion algorithm. Each
	// insertion is isolated so a panic can be attributed to the operation
	// being staged; the partially built private table is simply discarded.
	trees := make(methodTrees, 0, 9)
	var maxParams, maxSections uint16
	var buildErr error

	insertOne := func(r routeRegistration) {
		defer func() {
			if rec := recover(); rec != nil {
				buildErr = routeConflictFromPanic(changeID, r, rec)
			}
		}()
		root := trees.get(r.method)
		if root == nil {
			root = new(node)
			root.fullPath = "/"
			trees = append(trees, methodTree{method: r.method, root: root})
		}
		root.addRoute(r.path, r.handlers)
		if c := countParams(r.path); c > maxParams {
			maxParams = c
		}
		if c := countSections(r.path); c > maxSections {
			maxSections = c
		}
	}

	for _, r := range desired {
		if err := ctx.Err(); err != nil {
			return nil, missing, removedCount, err
		}
		insertOne(r)
		if buildErr != nil {
			return nil, missing, removedCount, buildErr
		}
	}
	for _, r := range adds {
		if err := ctx.Err(); err != nil {
			return nil, missing, removedCount, err
		}
		insertOne(r)
		if buildErr != nil {
			return nil, missing, removedCount, buildErr
		}
		desired = append(desired, r)
	}

	// Apply the same escaped-colon normalization the engine performs once
	// on the legacy trees before serving, so a published view resolves the
	// same patterns as generation 0.
	for _, tree := range trees {
		updateRouteTree(tree.root)
	}

	view := &RouteView{
		trees:       trees,
		routes:      desired,
		maxParams:   maxParams,
		maxSections: maxSections,
	}
	return view, missing, removedCount, nil
}

// routeConflictFromPanic converts a tree insertion panic (always a string in
// the current tree code) into a structured *RouteConflictError, parsing the
// enhanced message's quoted source paths when present.
func routeConflictFromPanic(changeID string, attempted routeRegistration, rec any) error {
	msg := fmt.Sprint(rec)
	ce := &RouteConflictError{
		ChangeID:      changeID,
		Method:        attempted.method,
		Path:          attempted.path,
		NewPath:       attempted.path,
		LegacyMessage: msg,
	}
	// The enhanced suffix looks like:
	//   ... (conflicting routes: new path "/new/p", existing path "/old/p")
	if idx := strings.Index(msg, "(conflicting routes:"); idx >= 0 {
		suffix := msg[idx:]
		ce.NewPath = extractQuotedAfter(suffix, "new path")
		ce.ExistingPath = extractQuotedAfter(suffix, "existing path")
	}
	// Best-effort method attribution for the existing route is not carried
	// by the tree panic; leave ExistingMethod empty rather than guessing.
	return ce
}

// extractQuotedAfter returns the first double-quoted string following marker
// in s.
func extractQuotedAfter(s, marker string) string {
	mi := strings.Index(s, marker)
	if mi < 0 {
		return ""
	}
	rest := s[mi+len(marker):]
	first := strings.IndexByte(rest, '"')
	if first < 0 {
		return ""
	}
	rest = rest[first+1:]
	second := strings.IndexByte(rest, '"')
	if second < 0 {
		return ""
	}
	return rest[:second]
}

// normalizedFingerprint hashes the canonical (method, absolute path, handler
// identity) content of a change so identical submissions with different IDs
// (or empty IDs) are recognized as the same change. Handler chains are hashed
// by func code pointer, which is stable across chain allocations that wrap
// the same handler functions.
func normalizedFingerprint(ch *RouteChange, prefix string) string {
	if ch == nil {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "prefix=%s\n", prefix)
	addTokens := make([]string, 0, len(ch.Add))
	for _, e := range ch.Add {
		path := e.Path
		if prefix != "" {
			path = joinPaths(prefix, e.Path)
		}
		addTokens = append(addTokens, "A|"+e.Method+"|"+path+"|"+handlerChainFingerprint(e.Handlers))
	}
	removeTokens := make([]string, 0, len(ch.Remove))
	for _, r := range ch.Remove {
		path := r.Path
		if prefix != "" {
			path = joinPaths(prefix, r.Path)
		}
		removeTokens = append(removeTokens, "R|"+r.Method+"|"+path)
	}
	// Sort tokens so operation order does not change the identity of the
	// same desired set.
	sort.Strings(addTokens)
	sort.Strings(removeTokens)
	for _, t := range addTokens {
		fmt.Fprintln(h, t)
	}
	for _, t := range removeTokens {
		fmt.Fprintln(h, t)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func handlerChainFingerprint(chain HandlersChain) string {
	var b strings.Builder
	for _, handler := range chain {
		if handler == nil {
			b.WriteString("nil;")
			continue
		}
		v := reflect.ValueOf(handler)
		if v.Kind() == reflect.Func {
			fmt.Fprintf(&b, "%x;", v.Pointer())
		} else {
			b.WriteString("nonfunc;")
		}
	}
	return b.String()
}

// GroupChange is a fluent, group-scoped builder for one atomic RouteChange.
// It resolves relative paths against the group's base path and combines the
// group's inherited middleware exactly like RouterGroup.GET/Handle, so
// middleware inheritance is preserved by generation publishes.
type GroupChange struct {
	engine *Engine
	group  *RouterGroup
	change RouteChange
}

// Change starts a group-scoped atomic route change with the given idempotency
// key. Use "" to let the engine generate one (content fingerprint
// deduplication still applies).
//
// Usage:
//
//	res, err := r.Group("/api/v1").Change("add-orders-v2").
//	    GET("/orders", listOrders).
//	    POST("/orders", createOrder).
//	    Remove("GET", "/legacy-orders").
//	    Apply(ctx)
func (group *RouterGroup) Change(id string) *GroupChange {
	return &GroupChange{
		engine: group.engine,
		group:  group,
		change: RouteChange{ID: id},
	}
}

// NewRouteChange is an alias for Change with the "RouteChange" vocabulary.
func (group *RouterGroup) NewRouteChange(id string) *GroupChange { return group.Change(id) }

// NewChange is a short alias for Change.
func (group *RouterGroup) NewChange(id string) *GroupChange { return group.Change(id) }

// ID overrides the idempotency key after construction.
func (gc *GroupChange) ID(id string) *GroupChange {
	gc.change.ID = id
	return gc
}

// Reason attaches an audit note to the change.
func (gc *GroupChange) Reason(reason string) *GroupChange {
	gc.change.Reason = reason
	return gc
}

// Add appends one route for method and relativePath with the group's combined
// middleware chain.
func (gc *GroupChange) Add(method, relativePath string, handlers ...HandlerFunc) *GroupChange {
	absolutePath := gc.group.calculateAbsolutePath(relativePath)
	chain := gc.group.combineHandlers(handlers)
	gc.change.Add = append(gc.change.Add, RouteEntry{
		Method:   method,
		Path:     absolutePath,
		Handlers: chain,
	})
	return gc
}

// GET adds a GET route to the change.
func (gc *GroupChange) GET(relativePath string, handlers ...HandlerFunc) *GroupChange {
	return gc.Add(http.MethodGet, relativePath, handlers...)
}

// POST adds a POST route to the change.
func (gc *GroupChange) POST(relativePath string, handlers ...HandlerFunc) *GroupChange {
	return gc.Add(http.MethodPost, relativePath, handlers...)
}

// PUT adds a PUT route to the change.
func (gc *GroupChange) PUT(relativePath string, handlers ...HandlerFunc) *GroupChange {
	return gc.Add(http.MethodPut, relativePath, handlers...)
}

// PATCH adds a PATCH route to the change.
func (gc *GroupChange) PATCH(relativePath string, handlers ...HandlerFunc) *GroupChange {
	return gc.Add(http.MethodPatch, relativePath, handlers...)
}

// DELETE adds a DELETE route to the change.
func (gc *GroupChange) DELETE(relativePath string, handlers ...HandlerFunc) *GroupChange {
	return gc.Add(http.MethodDelete, relativePath, handlers...)
}

// OPTIONS adds an OPTIONS route to the change.
func (gc *GroupChange) OPTIONS(relativePath string, handlers ...HandlerFunc) *GroupChange {
	return gc.Add(http.MethodOptions, relativePath, handlers...)
}

// HEAD adds a HEAD route to the change.
func (gc *GroupChange) HEAD(relativePath string, handlers ...HandlerFunc) *GroupChange {
	return gc.Add(http.MethodHead, relativePath, handlers...)
}

// QUERY adds a QUERY route to the change (RFC 10008).
func (gc *GroupChange) QUERY(relativePath string, handlers ...HandlerFunc) *GroupChange {
	return gc.Add(MethodQuery, relativePath, handlers...)
}

// Any adds the route for every method in anyMethods (GET, POST, PUT, PATCH,
// HEAD, OPTIONS, DELETE, CONNECT, TRACE, QUERY) as entries of one change.
// A conflict in any method tree rejects the whole change.
func (gc *GroupChange) Any(relativePath string, handlers ...HandlerFunc) *GroupChange {
	for _, method := range anyMethods {
		gc.Add(method, relativePath, handlers...)
	}
	return gc
}

// Match adds the route for the declared methods as entries of one change.
func (gc *GroupChange) Match(methods []string, relativePath string, handlers ...HandlerFunc) *GroupChange {
	for _, method := range methods {
		gc.Add(method, relativePath, handlers...)
	}
	return gc
}

// Remove schedules removal of the route registered for method at
// relativePath (resolved against the group prefix). Method "" or "*" removes
// the path pattern from every method tree.
func (gc *GroupChange) Remove(method, relativePath string) *GroupChange {
	absolutePath := gc.group.calculateAbsolutePath(relativePath)
	gc.change.Remove = append(gc.change.Remove, RouteRef{Method: method, Path: absolutePath})
	return gc
}

// RemovePath removes the path pattern from every method tree.
func (gc *GroupChange) RemovePath(relativePath string) *GroupChange {
	return gc.Remove("", relativePath)
}

// Change returns the accumulated RouteChange value (for inspection or for
// submitting through Engine.ApplyRouteChange directly).
func (gc *GroupChange) Change() *RouteChange { return &gc.change }

// Type aliases for callers that prefer the "Generation"/"Outcome" vocabulary.
type (
	// RouteGeneration is an alias for RouteView, the immutable published
	// routing snapshot.
	RouteGeneration = RouteView

	// ChangeOutcome is an alias for ChangeResult.
	ChangeOutcome = ChangeResult

	// GroupRouteChange is an alias for GroupChange.
	GroupRouteChange = GroupChange
)
