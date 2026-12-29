package logging

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/synctest"
)

func TestSecretRotationKeepsBoundedHistory(t *testing.T) {
	var s secretSet
	const current = "current-key-still-valid"
	s.add(current)
	for i := range 3 * maxSecrets {
		s.add(fmt.Sprintf("retired-key-%04d", i))
		s.add(current) // providers re-register keys that survive rotation
	}
	keys := s.list()
	if len(keys) != maxSecrets {
		t.Fatalf("cached secrets = %d, want %d", len(keys), maxSecrets)
	}
	if scrub("active "+current+" last retired-key-0191", keys, true) != "active [REDACTED] last [REDACTED]" {
		t.Fatal("registered current or latest value was not scrubbed")
	}
	if scrub("retired-key-0001", keys, true) != "retired-key-0001" {
		t.Fatal("historical value was retained after the cache rotated")
	}
}

func TestInFlightErrorOmitsKeyAfterRotation(t *testing.T) {
	const old = "old-in-flight-key"
	AddSecret(old)
	ctx := WithRequestID(t.Context(), "triggering-request")
	for i := range maxSecrets {
		AddSecret(fmt.Sprintf("replaced-during-flight-%d", i))
	}
	var logs bytes.Buffer
	New(&logs).WarnContext(ctx, "upstream failed", "err", errors.New("private echo "+old), "status", 502)
	if text := logs.String(); strings.Contains(text, old) || strings.Contains(text, "private echo") || !strings.Contains(text, `"request_id":"triggering-request"`) || !strings.Contains(text, `"err":"failed"`) {
		t.Fatalf("late error leaked or lost useful fields: %s", text)
	}
}

type writeFunc func([]byte) (int, error)

func (f writeFunc) Write(p []byte) (int, error) { return f(p) }

func TestSinkFailureAndShortWriteAreCounted(t *testing.T) {
	before := WriteFailures()
	for _, sink := range []io.Writer{
		writeFunc(func([]byte) (int, error) { return 0, errors.New("sink unavailable") }),
		writeFunc(func(p []byte) (int, error) { return len(p) - 1, nil }),
		io.Discard,
	} {
		New(sink).WarnContext(t.Context(), "synthetic sink observation")
	}
	if got := WriteFailures() - before; got != 2 {
		t.Fatalf("sink failures counted = %d, want 2", got)
	}
}

func TestSlowSinkBackpressuresInsteadOfQueueing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		l := New(writeFunc(func(p []byte) (int, error) {
			close(entered)
			<-release
			return len(p), nil
		}))
		go func() {
			l.WarnContext(t.Context(), "critical observation")
			close(done)
		}()
		<-entered
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("logger returned before the writer accepted the event")
		default:
			close(release)
		}
		<-done
	})
}
