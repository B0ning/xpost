package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestConcurrentSnapshotsAndSaves(t *testing.T) {
	store := openTempStore(t, StoreOptions{})
	ctx := context.Background()
	initialKey := "{{API_KEY_concurrent_123}}"
	if _, err := store.Save(ctx, baseInput(initialKey), 0); err != nil {
		t.Fatalf("initial Save: %v", err)
	}

	const (
		writerCount   = 4
		savesPerWrite = 8
		readerCount   = 6
	)
	errCh := make(chan error, writerCount+readerCount)
	done := make(chan struct{})
	var readers sync.WaitGroup
	for range readerCount {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				snap := store.Snapshot()
				if snap == nil {
					errCh <- errors.New("nil snapshot")
					return
				}
				view := snap.View()
				if view.Revision == 0 || len(view.Providers) != 1 || len(snap.Groups()) != 1 {
					errCh <- fmt.Errorf("inconsistent snapshot: %+v", view)
					return
				}
				providers := snap.Providers()
				if len(providers) != 1 || providers[0].APIKey != initialKey {
					errCh <- fmt.Errorf("unexpected provider copy: %+v", providers)
					return
				}
				if _, err := json.Marshal(snap); err != nil {
					errCh <- fmt.Errorf("marshal snapshot: %w", err)
					return
				}
				if sanitized := snap.Sanitize("error " + providers[0].APIKey); sanitized == providers[0].APIKey {
					errCh <- errors.New("Sanitize did not redact key")
					return
				}
			}
		}()
	}

	var writers sync.WaitGroup
	for w := range writerCount {
		writers.Add(1)
		go func(writer int) {
			defer writers.Done()
			for i := range savesPerWrite {
				input := baseInput("")
				input.Providers[0].Model = fmt.Sprintf("model-%d-%d", writer, i)
				for {
					revision := store.Snapshot().Revision()
					_, err := store.Save(ctx, input, revision)
					if err == nil {
						break
					}
					if errors.Is(err, ErrRevisionConflict) {
						runtime.Gosched()
						continue
					}
					errCh <- fmt.Errorf("writer %d save failed: %w", writer, err)
					return
				}
			}
		}(w)
	}
	writers.Wait()
	close(done)
	readers.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	wantRevision := uint64(1 + writerCount*savesPerWrite)
	final := store.Snapshot()
	if final.Revision() != wantRevision {
		t.Fatalf("final revision = %d, want %d", final.Revision(), wantRevision)
	}
	p, ok := final.Provider("p1")
	if !ok || p.APIKey != initialKey {
		t.Fatalf("concurrent saves lost provider key: %+v ok=%v", p, ok)
	}
	assertNoTempFiles(t, filepath.Dir(store.Path()))
}

func TestConcurrentSameRevisionOnlyOneWins(t *testing.T) {
	store := openTempStore(t, StoreOptions{})
	ctx := context.Background()
	if _, err := store.Save(ctx, baseInput("{{API_KEY_race_123456}}"), 0); err != nil {
		t.Fatalf("initial Save: %v", err)
	}

	start := make(chan struct{})
	results := make(chan error, 2)
	for i := range 2 {
		go func(index int) {
			<-start
			input := baseInput("")
			input.Providers[0].Model = fmt.Sprintf("racer-%d", index)
			_, err := store.Save(ctx, input, 1)
			results <- err
		}(i)
	}
	close(start)
	first, second := <-results, <-results

	successes, conflicts := 0, 0
	for _, err := range []error{first, second} {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrRevisionConflict):
			conflicts++
		default:
			t.Fatalf("unexpected Save error: %v", err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("successes=%d conflicts=%d, want 1/1", successes, conflicts)
	}
	if store.Snapshot().Revision() != 2 {
		t.Fatalf("revision = %d, want 2", store.Snapshot().Revision())
	}
	assertNoTempFiles(t, filepath.Dir(store.Path()))
}
