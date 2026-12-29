package workctx

import (
	"context"
	"testing"
	"time"
)

func TestWithLifetimeCancelsDetachedTimeout(t *testing.T) {
	life, stop := context.WithCancel(context.Background())
	defer stop()
	ctx := WithLifetime(context.Background(), life)
	work, cancel := WithTimeout(ctx, time.Minute)
	defer cancel()
	stop()
	select {
	case <-work.Done():
	case <-time.After(time.Second):
		t.Fatal("lifetime cancellation did not reach detached work")
	}
	if work.Err() == nil {
		t.Fatal("detached work remained uncanceled")
	}
}
