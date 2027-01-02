package progress

import (
	"context"
	"sync"
	"testing"
)

func TestNilTrackerIgnoresEverything(t *testing.T) {
	tracker := From(context.Background())
	tracker.Advance(StageSend)
	tracker.AddUnits(2)
	tracker.UnitDone()
	tracker.Begin(Note{Kind: NoteMirrorRetry})()
	if tracker.Snapshot() != (Snapshot{}) || tracker.Changed() != nil {
		t.Fatal("nil tracker recorded state")
	}
}

func TestStagesOnlyMoveForward(t *testing.T) {
	tracker := New()
	tracker.Advance(StageTranslate)
	tracker.Advance(StageFetch)
	if got := tracker.Snapshot().Stage; got != StageTranslate {
		t.Fatalf("stage = %d, want translate", got)
	}
}

func TestNewestUnclearedNoteIsShown(t *testing.T) {
	tracker := New()
	clearFirst := tracker.Begin(Note{Kind: NoteTranslateFallback, Attempt: 2, Max: 3})
	clearSecond := tracker.Begin(Note{Kind: NoteTranslateRetry, Attempt: 2, Max: 2})
	if got := tracker.Snapshot().Note.Kind; got != NoteTranslateRetry {
		t.Fatalf("note = %d, want the newest", got)
	}
	clearSecond()
	clearSecond()
	if got := tracker.Snapshot().Note.Kind; got != NoteTranslateFallback {
		t.Fatalf("note = %d, want the outer fallback again", got)
	}
	clearFirst()
	if got := tracker.Snapshot().Note; got != (Note{}) {
		t.Fatalf("note left behind: %+v", got)
	}
}

func TestConcurrentReportsNeverBlockWithoutReader(t *testing.T) {
	tracker := New()
	ctx := WithTracker(context.Background(), tracker)
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			From(ctx).AddUnits(1)
			defer From(ctx).UnitDone()
			From(ctx).Begin(Note{Kind: NoteTranslateRetry})()
		})
	}
	wg.Wait()
	if got := tracker.Snapshot(); got.Done != 50 || got.Total != 50 || got.Note != (Note{}) {
		t.Fatalf("snapshot = %+v", got)
	}
}
