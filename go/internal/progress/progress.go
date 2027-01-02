// Package progress carries user-visible parse status from the layers that do
// the work (upstream, service, translate) to the one that shows it (telegram).
//
// A Tracker travels in the context, so detached single-flight work keeps
// reporting to the delivery that started it. Every call is a cheap in-memory
// update and a no-op without a Tracker: reporting never performs I/O, never
// blocks the parse, and never carries post text, URLs or provider names.
package progress

import (
	"context"
	"slices"
	"sync"
)

// Stage is one coarse step of a parse. Stages only move forward.
type Stage int

const (
	StageStart Stage = iota
	StageResolve
	StageFetch
	StageContext
	StageTranslate
	StageSend
)

// NoteKind names a transient condition shown next to the stage.
type NoteKind int

const (
	NoteNone NoteKind = iota
	// NoteMirrorSlow: the primary mirror is slow and a second one was started.
	NoteMirrorSlow
	// NoteMirrorRetry: the same mirror is being asked again.
	NoteMirrorRetry
	// NoteMirrorFallback: the primary mirror failed and others are being tried.
	NoteMirrorFallback
	// NoteTranslateRetry: the same translation provider is being asked again.
	NoteTranslateRetry
	// NoteTranslateFallback: the next translation provider is being tried.
	NoteTranslateFallback
	// NoteSendRetry: Telegram rejected a message and a simpler one follows.
	NoteSendRetry
)

// Note is a retry or fallback in progress. Attempt and Max are 1-based and
// zero when unknown.
type Note struct {
	Kind    NoteKind
	Attempt int
	Max     int
}

// Snapshot is a consistent copy of the current state.
type Snapshot struct {
	Stage Stage
	// Done and Total count translation units; Total grows as the thread is
	// discovered.
	Done, Total int
	// Note is the newest condition that has not been cleared yet.
	Note Note
}

type activeNote struct {
	id   uint64
	note Note
}

// Tracker accumulates progress for one delivery. It is safe for concurrent use
// and a nil Tracker ignores every call.
type Tracker struct {
	changed chan struct{}

	mu          sync.Mutex
	stage       Stage
	done, total int
	notes       []activeNote
	nextNote    uint64
}

func New() *Tracker {
	return &Tracker{changed: make(chan struct{}, 1)}
}

// Changed receives a coalesced signal after the state changed.
func (t *Tracker) Changed() <-chan struct{} {
	if t == nil {
		return nil
	}
	return t.changed
}

func (t *Tracker) Snapshot() Snapshot {
	if t == nil {
		return Snapshot{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	snapshot := Snapshot{Stage: t.stage, Done: t.done, Total: t.total}
	if len(t.notes) > 0 {
		snapshot.Note = t.notes[len(t.notes)-1].note
	}
	return snapshot
}

func (t *Tracker) signal() {
	select {
	case t.changed <- struct{}{}:
	default:
	}
}

// Advance moves to a later stage; an earlier stage is ignored, because parallel
// branches of one thread finish in any order.
func (t *Tracker) Advance(stage Stage) {
	if t == nil {
		return
	}
	t.mu.Lock()
	moved := stage > t.stage
	if moved {
		t.stage = stage
	}
	t.mu.Unlock()
	if moved {
		t.signal()
	}
}

// Begin shows a note until the returned function is called. The function is
// idempotent.
func (t *Tracker) Begin(note Note) func() {
	if t == nil {
		return func() {}
	}
	t.mu.Lock()
	t.nextNote++
	id := t.nextNote
	t.notes = append(t.notes, activeNote{id: id, note: note})
	t.mu.Unlock()
	t.signal()
	return func() {
		t.mu.Lock()
		before := len(t.notes)
		t.notes = slices.DeleteFunc(t.notes, func(active activeNote) bool { return active.id == id })
		removed := len(t.notes) != before
		t.mu.Unlock()
		if removed {
			t.signal()
		}
	}
}

// AddUnits registers translation work and enters the translation stage.
func (t *Tracker) AddUnits(count int) {
	if t == nil || count <= 0 {
		return
	}
	t.mu.Lock()
	t.total += count
	t.stage = max(t.stage, StageTranslate)
	t.mu.Unlock()
	t.signal()
}

// UnitDone finishes one registered unit, whether or not it succeeded.
func (t *Tracker) UnitDone() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.done = min(t.done+1, t.total)
	t.mu.Unlock()
	t.signal()
}

type contextKey struct{}

// WithTracker attaches t to ctx and everything derived from it.
func WithTracker(ctx context.Context, t *Tracker) context.Context {
	return context.WithValue(ctx, contextKey{}, t)
}

// From returns the Tracker in ctx, or nil. All Tracker methods accept nil.
func From(ctx context.Context) *Tracker {
	t, _ := ctx.Value(contextKey{}).(*Tracker)
	return t
}
