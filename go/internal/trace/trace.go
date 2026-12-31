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
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Alphabet is Crockford-style base32 without I, L, O and U: the characters most
// often confused when a user copies an id by eye or by voice.
const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// Preserve the eight-character reference already shown to users.
const idLength = 8

// Store keeps the most recent traces. Bounds are deliberate: this is a debugging
// aid, not an audit log, and it must never grow without limit in a long-lived
// process.
type Store struct {
	mu      sync.Mutex
	order   []string
	next    int
	entries map[string]*traceEntry

	maxTraces int
	maxEvents int
	maxDetail int
	now       func() time.Time
}

type traceEntry struct {
	sequence *sequence
	events   []Event
	summary  botSummary
}

// In-flight contexts share the cursor, not the ring, so eviction releases the
// records and late calls still have a distinct, monotonically increasing seq.
type sequence struct {
	last    uint64 // guarded by Store.mu
	evicted atomic.Bool
}

// BotEvent contains only normalized, non-content metadata. Call is the start
// event's sequence number, even when other calls finish in between.
type BotEvent struct {
	Call       uint64 `json:"call"`
	CallID     uint64 `json:"call_id"`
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
	Unconfirmed uint64 `json:"unconfirmed"`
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
	if bot.Outcome == "" {
		counts.Attempts++
		counts.Unconfirmed++
		return
	}
	// The call handle is finished once by the Bot API caller. Missing ends
	// mean unconfirmed, not that the API did not execute the call.
	if counts.Unconfirmed > 0 {
		counts.Unconfirmed--
	}
	switch bot.Outcome {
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
	for {
		id := NewID()
		if s.start(id) != nil {
			return id
		}
	}
}

func (s *Store) start(id string) *sequence {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries[id] != nil {
		return nil
	}
	if len(s.order) < s.maxTraces {
		s.order = append(s.order, id)
	} else {
		oldest := s.order[s.next]
		s.entries[oldest].sequence.evicted.Store(true)
		delete(s.entries, oldest)
		s.order[s.next] = id
		s.next = (s.next + 1) % s.maxTraces
	}
	seq := &sequence{}
	s.entries[id] = &traceEntry{sequence: seq}
	return seq
}

// Track starts retaining events for a server-issued ID already in ctx. Use it
// after input validation/admission, not for every request carrying a reference.
func (s *Store) Track(ctx context.Context) context.Context {
	id := ID(ctx)
	if s == nil || id == "" {
		return ctx
	}
	seq := s.start(id)
	if seq == nil {
		return ctx // never attach to a different operation's ID on a collision
	}
	return context.WithValue(ctx, recorderKey{}, recorder{store: s, id: id, sequence: seq})
}

// Add appends one event. Unknown ids are ignored: a trace may have been evicted.
func (s *Store) Add(id, stage, detail string) {
	s.appendEvent(id, nil, Event{Stage: stage, Detail: detail})
}

func (s *Store) appendEvent(id string, seq *sequence, event Event) uint64 {
	if s == nil || id == "" {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[id]
	if seq == nil {
		if entry == nil {
			return 0
		}
		seq = entry.sequence
	}
	seq.last++
	if entry == nil || entry.sequence != seq {
		return seq.last
	}
	event.Seq, event.At = seq.last, s.now()
	if len(event.Detail) > s.maxDetail {
		i := 0
		for pos := range event.Detail {
			if i == s.maxDetail {
				event.Detail = event.Detail[:pos] + "…"
				break
			}
			i++
		}
	}
	if bot := event.Bot; bot != nil {
		if bot.Outcome == "" {
			bot.Call = event.Seq
		}
		bot.CallID = bot.Call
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

// Unscoped events occupy a separate range (still exactly representable in JSON
// number consumers) so they cannot masquerade as retained trace calls.
const unscopedBase = 1 << 52

// RecordBot updates counters and the event ring under the same lock. The caller
// logs structured fields directly, including calls without a stored trace.
func RecordBot(ctx context.Context, bot BotEvent) uint64 {
	stage := "bot_start"
	if bot.Outcome != "" {
		stage = "bot_finish"
	}
	if rec, ok := ctx.Value(recorderKey{}).(recorder); ok && rec.sequence != nil {
		return rec.store.appendEvent(rec.id, rec.sequence, Event{Stage: stage, Detail: bot.Method, Bot: &bot})
	}
	return unscopedBase + untracedSeq.Add(1)
}

// Window describes retention, not execution. Zero sequences mean no records
// have been captured in this trace; each bot summary tracks unconfirmed ends
// independent of the record window.
type Window struct {
	Truncated   bool   `json:"truncated"`
	FirstSeq    uint64 `json:"first_seq"`
	LastSeq     uint64 `json:"last_seq"`
	Overwritten uint64 `json:"overwritten"`
}

type snapshot struct {
	ID      string     `json:"id"`
	Events  []Event    `json:"events"`
	Summary botSummary `json:"summary"`
	Window  Window     `json:"window"`
}

// Snapshot returns the events of one trace, oldest first.
func (s *Store) Snapshot(id string) ([]Event, bool) {
	view, ok := s.snapshot(id, true)
	return view.Events, ok
}

func (s *Store) snapshot(id string, includePrivate bool) (snapshot, bool) {
	if s == nil {
		return snapshot{}, false
	}
	s.mu.Lock()
	entry := s.entries[id]
	if entry == nil {
		s.mu.Unlock()
		return snapshot{}, false
	}
	view := snapshot{ID: id, Summary: entry.summary}
	start := 0
	if last := entry.sequence.last; last != 0 {
		overwritten := last - uint64(len(entry.events))
		view.Window = Window{Truncated: overwritten != 0, FirstSeq: overwritten + 1, LastSeq: last, Overwritten: overwritten}
		start = int(overwritten % uint64(s.maxEvents))
	}
	view.Events = make([]Event, len(entry.events))
	n := copy(view.Events, entry.events[start:])
	copy(view.Events[n:], entry.events[:start])
	s.mu.Unlock()
	for i := range view.Events {
		event := &view.Events[i]
		if !includePrivate && event.private {
			event.Detail = ""
		}
		if includePrivate && event.Bot != nil {
			bot := *event.Bot
			event.Bot = &bot
		}
	}
	return view, true
}

// Lookup encodes a process-local diagnostic snapshot. An overwritten event or
// evicted ID is not proof that work did not run. Never expose this on HTTP.
func (s *Store) Lookup(id string) (json.RawMessage, bool) {
	view, ok := s.snapshot(id, false)
	if !ok {
		return nil, false
	}
	payload, err := json.Marshal(view)
	return payload, err == nil
}

// NewID issues a user-facing reference without allocating an in-memory trace.
func NewID() string {
	var buf [idLength]byte
	rand.Read(buf[:])
	for index, value := range buf {
		buf[index] = alphabet[int(value)%len(alphabet)]
	}
	return string(buf[:])
}

// --- context plumbing -------------------------------------------------------
//
// The id travels in the context so any layer (upstream, translate, card) can
// append an event without threading a logger through every signature.

type recorderKey struct{}

// WithRecorder attaches a store and trace id to ctx. A lost window is not
// reopened under the same ID; logs can still carry that ID after eviction.
func WithRecorder(ctx context.Context, store *Store, id string) context.Context {
	if store == nil || id == "" {
		return ctx
	}
	store.mu.Lock()
	var seq *sequence
	if entry := store.entries[id]; entry != nil {
		seq = entry.sequence
	}
	store.mu.Unlock()
	return context.WithValue(ctx, recorderKey{}, recorder{store: store, id: id, sequence: seq})
}

// WithID correlates logs with a server-issued reference without retaining any
// events. It must not receive a caller-supplied ID.
func WithID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, recorderKey{}, recorder{id: id})
}

type recorder struct {
	store    *Store
	id       string
	sequence *sequence
}

// Retention reports the current in-process window state, not sink delivery.
func Retention(ctx context.Context) string {
	rec, ok := ctx.Value(recorderKey{}).(recorder)
	if !ok || rec.store == nil {
		return "not_tracked"
	}
	if rec.sequence == nil || rec.sequence.evicted.Load() {
		return "evicted"
	}
	return "in_memory"
}

type detachedIDKey struct{}

// ID returns the trace id carried by ctx, or "".
func ID(ctx context.Context) string {
	if rec, ok := ctx.Value(recorderKey{}).(recorder); ok {
		return rec.id
	}
	if id, ok := ctx.Value(detachedIDKey{}).(string); ok {
		return id
	}
	return ""
}

// WithoutRecorder returns ctx with any trace recorder detached. Rejected and
// ignored Telegram updates use it so transport calls cannot write business
// trace events even if the caller supplied a trace context. The id stays in
// the context so transport logs can still be correlated without retaining
// business events or granting a log lookup capability.
func WithoutRecorder(ctx context.Context) context.Context {
	rec, ok := ctx.Value(recorderKey{}).(recorder)
	if !ok {
		return ctx
	}
	ctx = context.WithValue(ctx, recorderKey{}, nil)
	if rec.id != "" {
		ctx = context.WithValue(ctx, detachedIDKey{}, rec.id)
	}
	return ctx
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

// LogPrivate retains detail only in the internal Snapshot, not in Lookup or the sink.
func LogPrivate(ctx context.Context, stage, format string, args ...any) {
	log(ctx, stage, true, format, args...)
}

func log(ctx context.Context, stage string, private bool, format string, args ...any) {
	rec, ok := ctx.Value(recorderKey{}).(recorder)
	if !ok || rec.store == nil {
		return
	}
	var detail string
	if rec.sequence != nil && !rec.sequence.evicted.Load() {
		detail = formatDetail(format, args)
	}
	if rec.sequence != nil {
		rec.store.appendEvent(rec.id, rec.sequence, Event{Stage: stage, Detail: detail, private: private})
	}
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

// Raw transport errors can contain the destination or an upstream response.
// Legacy call sites still get a useful category without formatting that data.
func formatDetail(format string, args []any) string {
	var safe []any
	for i, arg := range args {
		if err, ok := arg.(error); ok {
			if safe == nil {
				safe = slices.Clone(args)
			}
			switch {
			case errors.Is(err, context.Canceled):
				safe[i] = "canceled"
			case errors.Is(err, context.DeadlineExceeded):
				safe[i] = "timeout"
			default:
				safe[i] = "failed"
			}
		}
	}
	if safe != nil {
		args = safe
	}
	return fmt.Sprintf(format, args...)
}

// ToContext is exported for callers that only have a store and an id.
func (s *Store) ToContext(ctx context.Context, id string) context.Context {
	return WithRecorder(ctx, s, id)
}
