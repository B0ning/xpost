package app

import (
	"context"
	"testing"
	"time"
)

type panickingHandler struct{ done chan struct{} }

func (p panickingHandler) Handle(context.Context, map[string]any) error {
	defer close(p.done)
	panic("boom")
}

type slowHandler struct{ done chan struct{} }

func (s slowHandler) Handle(ctx context.Context, _ map[string]any) error {
	defer close(s.done)
	<-ctx.Done()
	return ctx.Err()
}

// A panicking update is logged and swallowed; the caller (and the process) keeps
// running.
func TestRunUpdateSafelySwallowsPanic(t *testing.T) {
	handler := panickingHandler{done: make(chan struct{})}
	runUpdateSafely(map[string]any{"update_id": 1}, handler)
	select {
	case <-handler.done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler never ran")
	}
	// Give the deferred recover a moment; reaching here alive is the assertion.
	time.Sleep(50 * time.Millisecond)
}

// The update runs with a deadline, so a wedged handler cannot leak forever.
func TestRunUpdateSafelyAppliesDeadline(t *testing.T) {
	handler := slowHandler{done: make(chan struct{})}
	start := time.Now()
	runUpdateWithDeadline(map[string]any{"update_id": 2}, handler, 100*time.Millisecond)
	select {
	case <-handler.done:
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("deadline not applied: %v", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler had no deadline")
	}
}

var _ updateHandler = panickingHandler{}
var _ updateHandler = slowHandler{}
