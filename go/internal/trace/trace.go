// Package trace records a short, user-quotable id for every parse and keeps the
// events of that parse in memory.
//
// Why: a report like "this post's image is missing" is hard to act on. The id
// printed under the `via:` line lets the user quote one token, and the retained
// events show which variant was rejected, whether translation ran, and what the
// upstream returned.
package trace

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Alphabet is Crockford-style base32 without I, L, O and U: the characters most
// often confused when a user copies an id by eye or by voice.
const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// idLength keeps ids short enough to paste in chat yet wide enough (40 bits) that
// two parses never collide in practice.
const idLength = 8

// Store keeps the most recent traces. Bounds are deliberate: this is a debugging
// aid, not an audit log, and it must never grow without limit in a long-lived
// process.
type Store struct {
	mu      sync.Mutex
	order   []string
	entries map[string]*traceEntry

	maxTraces int
	maxEvents int
	maxDetail int
	now       func() time.Time
}

type traceEntry struct {
	seq     uint64
	events  []Event
	summary botSummary
}

// BotEvent contains only normalized, non-content metadata. Call is the start
// event's sequence number, even when other calls finish in between.
type BotEvent struct {
	Call       uint64 `json:"call"`
	Method     string `json:"method"`
	Action     string `json:"action"`
	Kind       string `json:"kind"`
	Target     string `json:"target"`
	Percent    int    `json:"percent,omitzero"`
	Status     int    `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	Outcome    string `json:"outcome,omitempty"`
}

type botCounts struct {
	Attempts    uint64 `json:"attempts"`
	Success     uint64 `json:"success"`
	Failed      uint64 `json:"failed"`
	NotModified uint64 `json:"not_modified"`
}

type botSummary struct {
	Send         botCounts `json:"send"`
	Edit         botCounts `json:"edit"`
	InlineAnswer botCounts `json:"inline_answer"`
	Ack          botCounts `json:"ack"`
	Other        botCounts `json:"other"`
}

func (s *botSummary) record(bot BotEvent) {
	counts := &s.Other
	switch bot.Action {
	case "send":
		counts = &s.Send
	case "edit":
		counts = &s.Edit
	case "inline_answer":
		counts = &s.InlineAnswer
	case "ack":
		counts = &s.Ack
	}
	switch bot.Outcome {
	case "":
		counts.Attempts++
	case "ok":
		counts.Success++
	case "not_modified":
		counts.NotModified++
	default:
		counts.Failed++
	}
}

// Event is one step of a parse.
type Event struct {
	Seq     uint64    `json:"seq"`
	At      time.Time `json:"at"`
	Stage   string    `json:"stage"`
	Detail  string    `json:"detail"`
	Bot     *BotEvent `json:"bot,omitempty"`
	private bool
}

func NewStore(maxTraces, maxEvents int) *Store {
	if maxTraces <= 0 {
		maxTraces = 400
	}
	if maxEvents <= 0 {
		maxEvents = 128
	}
	return &Store{
		entries:   map[string]*traceEntry{},
		maxTraces: maxTraces,
		maxEvents: maxEvents,
		maxDetail: 600,
		now:       time.Now,
	}
}

// Start creates a trace and returns its id.
func (s *Store) Start() string {
	if s == nil {
		return ""
	}
	id := newID()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.order) >= s.maxTraces {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.entries, oldest)
	}
	s.order = append(s.order, id)
	s.entries[id] = &traceEntry{}
	return id
}

// Add appends one event. Unknown ids are ignored: a trace may have been evicted.
func (s *Store) Add(id, stage, detail string) {
	s.appendEvent(id, Event{Stage: stage, Detail: detail})
}

func (s *Store) appendEvent(id string, event Event) uint64 {
	if s == nil || id == "" {
		return 0
	}
	if len(event.Detail) > s.maxDetail && len([]rune(event.Detail)) > s.maxDetail {
		event.Detail = string([]rune(event.Detail)[:s.maxDetail]) + "…"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[id]
	if entry == nil {
		return 0
	}
	entry.seq++
	event.Seq, event.At = entry.seq, s.now()
	if bot := event.Bot; bot != nil {
		if bot.Outcome == "" {
			bot.Call = event.Seq
		}
		entry.summary.record(*bot)
	}
	if len(entry.events) == s.maxEvents {
		entry.events[(event.Seq-1)%uint64(s.maxEvents)] = event
	} else {
		entry.events = append(entry.events, event)
	}
	return event.Seq
}

var untracedSeq atomic.Uint64

// RecordBot updates counters and the event ring under the same lock. The caller
// logs structured fields directly, including calls without a stored trace.
func RecordBot(ctx context.Context, bot BotEvent) uint64 {
	stage := "bot_start"
	if bot.Outcome != "" {
		stage = "bot_finish"
	}
	if rec, ok := ctx.Value(recorderKey{}).(recorder); ok {
		seq := rec.store.appendEvent(rec.id, Event{Stage: stage, Detail: bot.Method, Bot: &bot})
		if seq != 0 {
			return seq
		}
	}
	return untracedSeq.Add(1)
}

// Snapshot returns the events of one trace, oldest first.
func (s *Store) Snapshot(id string) ([]Event, bool) {
	events, _, ok := s.snapshot(id, false)
	return events, ok
}

func (s *Store) snapshot(id string, public bool) ([]Event, botSummary, bool) {
	if s == nil {
		return nil, botSummary{}, false
	}
	s.mu.Lock()
	entry := s.entries[id]
	if entry == nil {
		s.mu.Unlock()
		return nil, botSummary{}, false
	}
	summary := entry.summary
	start := 0
	if entry.seq > uint64(s.maxEvents) {
		start = int(entry.seq % uint64(s.maxEvents))
	}
	events := make([]Event, len(entry.events))
	n := copy(events, entry.events[start:])
	copy(events[n:], entry.events[:start])
	s.mu.Unlock()
	for i := range events {
		if public && events[i].private {
			events[i].Detail = ""
		}
		if !public && events[i].Bot != nil {
			bot := *events[i].Bot
			events[i].Bot = &bot
		}
	}
	return events, summary, true
}

// Lookup renders a consistent, public snapshot without private details.
func (s *Store) Lookup(id string) (json.RawMessage, bool) {
	events, summary, ok := s.snapshot(id, true)
	if !ok {
		return nil, false
	}
	payload, err := json.Marshal(map[string]any{"id": id, "events": events, "summary": summary})
	if err != nil {
		return nil, false
	}
	return payload, true
}

func newID() string {
	buf := make([]byte, idLength)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand failing is catastrophic; fall back to a time-derived id so
		// a parse still gets a usable token.
		return fmt.Sprintf("%08X", time.Now().UnixNano())
	}
	out := make([]byte, idLength)
	for index, value := range buf {
		out[index] = alphabet[int(value)%len(alphabet)]
	}
	return string(out)
}

// --- context plumbing -------------------------------------------------------
//
// The id travels in the context so any layer (upstream, translate, card) can
// append an event without threading a logger through every signature.

type recorderKey struct{}

// WithRecorder attaches a store and trace id to ctx.
func WithRecorder(ctx context.Context, store *Store, id string) context.Context {
	if store == nil || id == "" {
		return ctx
	}
	return context.WithValue(ctx, recorderKey{}, recorder{store: store, id: id})
}

type recorder struct {
	store *Store
	id    string
}

// ID returns the trace id carried by ctx, or "".
func ID(ctx context.Context) string {
	if rec, ok := ctx.Value(recorderKey{}).(recorder); ok {
		return rec.id
	}
	return ""
}

// WithoutRecorder returns ctx with any trace recorder detached. Rejected and
// ignored Telegram updates use it so transport calls cannot write business
// trace events even if the caller supplied a trace context.
func WithoutRecorder(ctx context.Context) context.Context {
	if _, ok := ctx.Value(recorderKey{}).(recorder); !ok {
		return ctx
	}
	return context.WithValue(ctx, recorderKey{}, nil)
}

// Sink receives every recorded event so the process log can mirror it. detail
// is empty for events recorded with LogPrivate.
type Sink func(ctx context.Context, stage, detail string, private bool)

var (
	sinkMu sync.RWMutex
	sink   Sink
)

// SetSink installs the process-log hook. The logging package sets it once at
// startup; leaving it nil keeps the store in-memory only.
func SetSink(fn Sink) {
	sinkMu.Lock()
	sink = fn
	sinkMu.Unlock()
}

// Log appends an event to the trace carried by ctx. It is a no-op without one, so
// call sites need no guards.
func Log(ctx context.Context, stage, format string, args ...any) {
	log(ctx, stage, false, format, args...)
}

// LogPrivate retains detail only in the internal Snapshot. Neither the public
// endpoint nor the process log receives its contents.
func LogPrivate(ctx context.Context, stage, format string, args ...any) {
	log(ctx, stage, true, format, args...)
}

func log(ctx context.Context, stage string, private bool, format string, args ...any) {
	rec, ok := ctx.Value(recorderKey{}).(recorder)
	if !ok {
		return
	}
	detail := fmt.Sprintf(format, args...)
	rec.store.appendEvent(rec.id, Event{Stage: stage, Detail: detail, private: private})
	sinkMu.RLock()
	emit := sink
	sinkMu.RUnlock()
	if emit == nil {
		return
	}
	if private {
		detail = ""
	}
	emit(ctx, stage, detail, private)
}

// ToContext is exported for callers that only have a store and an id.
func (s *Store) ToContext(ctx context.Context, id string) context.Context {
	return WithRecorder(ctx, s, id)
}
