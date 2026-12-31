package trace

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
)

func TestStartAddSnapshot(t *testing.T) {
	store := NewStore(10, 5)
	id := store.Start()
	if len(id) != idLength {
		t.Fatalf("id length = %d (%q)", len(id), id)
	}
	for _, char := range id {
		if !strings.ContainsRune(alphabet, char) {
			t.Fatalf("id contains ambiguous char %q", char)
		}
	}
	store.Add(id, "resolve", "id=1")
	store.Add(id, "translate", "rejected: echo")
	events, ok := store.Snapshot(id)
	if !ok || len(events) != 2 {
		t.Fatalf("events = %#v", events)
	}
	if events[0].Stage != "resolve" || events[1].Detail != "rejected: echo" {
		t.Fatalf("events = %#v", events)
	}
}

func TestEventCapKeepsNewest(t *testing.T) {
	store := NewStore(10, 3)
	id := store.Start()
	for i := 0; i < 10; i++ {
		store.Add(id, "stage", string(rune('a'+i)))
	}
	events, _ := store.Snapshot(id)
	for i, event := range events {
		if event.Seq != uint64(i+8) || event.Detail != string(rune('h'+i)) {
			t.Fatalf("wrong retained window: %#v", events)
		}
	}
	if len(events) != 3 {
		t.Fatalf("len = %d", len(events))
	}
}

func TestTraceCapEvictsOldest(t *testing.T) {
	store := NewStore(2, 4)
	first := store.Start()
	second := store.Start()
	third := store.Start()
	if _, ok := store.Snapshot(first); ok {
		t.Fatal("oldest trace not evicted")
	}
	if _, ok := store.Snapshot(second); !ok {
		t.Fatal("second trace lost")
	}
	if _, ok := store.Snapshot(third); !ok {
		t.Fatal("newest trace lost")
	}
}

func TestContextLogging(t *testing.T) {
	store := NewStore(10, 10)
	id := store.Start()
	ctx := store.ToContext(context.Background(), id)
	Log(ctx, "upstream", "fx 500 after %dms", 120)
	Log(context.Background(), "upstream", "ignored without recorder")
	events, _ := store.Snapshot(id)
	if len(events) != 1 || !strings.Contains(events[0].Detail, "120ms") {
		t.Fatalf("events = %#v", events)
	}
	if ID(ctx) != id {
		t.Fatalf("ID(ctx) = %q", ID(ctx))
	}
}

func TestWithoutRecorderKeepsIDWithoutStoringEvents(t *testing.T) {
	store := NewStore(10, 10)
	id := store.Start()
	ctx := store.ToContext(context.Background(), id)
	detached := WithoutRecorder(ctx)
	if got := ID(detached); got != id {
		t.Fatalf("detached ID = %q, want %q", got, id)
	}
	Log(detached, "upstream", "must not be retained")
	if events, ok := store.Snapshot(id); !ok || len(events) != 0 {
		t.Fatalf("detached event leaked into the trace: %#v", events)
	}
	if got := Retention(detached); got != "not_tracked" {
		t.Fatalf("detached retention = %q", got)
	}
}

func TestConcurrentUse(t *testing.T) {
	store := NewStore(50, 20)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				id := store.Start()
				store.Add(id, "stage", "x")
				store.Snapshot(id)
			}
		}()
	}
	wg.Wait()
}

func TestLookupOmitsPrivateAndTransportDetails(t *testing.T) {
	store := NewStore(1, 3)
	id := store.Start()
	ctx := store.ToContext(context.Background(), id)
	LogPrivate(ctx, "translate", "private output %s", "SECRET")
	Log(ctx, "resolve", "error: %v", errors.New("PRIVATE TRANSPORT RESPONSE"))
	raw, ok := store.Lookup(id)
	if !ok || strings.Contains(string(raw), "SECRET") || strings.Contains(string(raw), "PRIVATE TRANSPORT RESPONSE") || !strings.Contains(string(raw), "translate") || !strings.Contains(string(raw), "error: failed") {
		t.Fatalf("unexpected internal diagnostic: %s", raw)
	}
}

func TestConcurrentBotSummarySurvivesRollover(t *testing.T) {
	const workers, limit = 32, 5
	store := NewStore(1, limit)
	id := store.Start()
	var started, done sync.WaitGroup
	started.Add(workers)
	done.Add(workers)
	release := make(chan struct{})
	for i := range workers {
		go func() {
			defer done.Done()
			ctx := store.ToContext(context.Background(), id)
			event := BotEvent{Action: "edit", Method: "editMessageText"}
			event.Call = RecordBot(ctx, event)
			started.Done()
			<-release
			event.Outcome = []string{"ok", "timeout", "not_modified", "rate_limited"}[i%4]
			RecordBot(ctx, event)
			store.Lookup(id)
		}()
	}
	started.Wait()
	inflight, _ := store.Lookup(id)
	close(release)
	done.Wait()
	finished, _ := store.Lookup(id)
	for _, test := range []struct {
		data   json.RawMessage
		last   uint64
		counts botCounts
	}{
		{inflight, workers, botCounts{Attempts: workers, Unconfirmed: workers}},
		{finished, workers * 2, botCounts{Attempts: workers, Success: 8, Failed: 16, NotModified: 8}},
	} {
		var view struct {
			Events  []Event
			Summary botSummary
			Window  Window
		}
		if err := json.Unmarshal(test.data, &view); err != nil {
			t.Fatal(err)
		}
		if len(view.Events) != limit || view.Summary.Edit != test.counts ||
			view.Window != (Window{Truncated: true, FirstSeq: test.last - limit + 1, LastSeq: test.last, Overwritten: test.last - limit}) {
			t.Fatalf("wrong window or cumulative counts: %s", test.data)
		}
		for i, event := range view.Events {
			if event.Seq != test.last-limit+1+uint64(i) || event.Bot == nil || event.Bot.Call == 0 || event.Bot.Call > workers || event.Bot.CallID != event.Bot.Call {
				t.Fatalf("out-of-order or mispaired event: %s", test.data)
			}
		}
	}
	store.Start()
	if _, ok := store.Lookup(id); ok {
		t.Fatal("evicted trace still available")
	}
}

func TestLateBotFinishDoesNotReopenEvictedWindow(t *testing.T) {
	store := NewStore(1, 1)
	id := store.Start()
	ctx := store.ToContext(t.Context(), id)
	call := BotEvent{Action: "send", Method: "sendMessage"}
	call.Call = RecordBot(ctx, call)
	store.Add(id, "stage", "start overwritten")
	newer := store.Start()
	if Retention(ctx) != "evicted" {
		t.Fatal("in-flight context did not observe eviction")
	}
	call.Outcome = "timeout"
	finish := RecordBot(ctx, call)
	if finish != call.Call+2 {
		t.Fatalf("late finish seq = %d, want %d", finish, call.Call+2)
	}
	if _, ok := store.Lookup(id); ok {
		t.Fatal("late event reopened evicted window")
	}
	if events, ok := store.Snapshot(newer); !ok || len(events) != 0 {
		t.Fatalf("late event leaked into the next trace: %v %#v", ok, events)
	}
}

func TestDetailTruncated(t *testing.T) {
	store := NewStore(2, 4)
	id := store.Start()
	store.Add(id, "stage", strings.Repeat("x", 5000))
	events, _ := store.Snapshot(id)
	if len([]rune(events[0].Detail)) > store.maxDetail+1 {
		t.Fatalf("detail not truncated: %d", len(events[0].Detail))
	}
}
