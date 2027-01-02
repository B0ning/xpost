package telegram

import (
	"context"
	"sync"
	"time"

	"xpost/internal/progress"
	"xpost/internal/trace"
)

const (
	// progressInterval delays the first frame, so a fast parse goes straight
	// from the placeholder to the result.
	progressInterval = 2 * time.Second
	// progressMinGap spaces frames triggered by a status change.
	progressMinGap = 3 * time.Second
	// progressTick refreshes the elapsed time when nothing else changed. Long
	// parses tick more slowly: Telegram allows about 20 messages a minute in a
	// group, edits included, and a trace retains a bounded number of events.
	progressTick          = 5 * time.Second
	progressSlowTick      = 10 * time.Second
	progressSlowTickAfter = 30 * time.Second
	// progressMaxFailures stops the animation after repeated unanswered edits.
	progressMaxFailures = 2
)

// progressRunner owns the only goroutine allowed to write progress. stop()
// closes the gate and joins the worker, so the final sender then owns the
// message. After the join, sending and retrying may write single frames from
// the delivery goroutine itself, strictly between final edits.
type progressRunner struct {
	ctx     context.Context
	tracker *progress.Tracker
	style   progressStyle
	link    string
	traceID string
	edit    func(string) error
	started time.Time
	finish  chan struct{}
	done    chan struct{}
	once    sync.Once

	// The fields below belong to the worker until done is closed, then to the
	// delivery goroutine.
	ratio    float64
	shownAt  time.Time
	parsed   time.Duration
	failures int
	halted   bool
}

// newQuietRunner is a progress runner that does nothing: it is used when an
// existing message is re-rendered in place, where a progress bar would flicker
// over content the user already has.
func newQuietRunner(ctx context.Context) *progressRunner {
	r := &progressRunner{ctx: ctx, finish: make(chan struct{}), done: make(chan struct{})}
	close(r.done)
	return r
}

// newProgress starts the worker and returns a context that reports to it.
func newProgress(ctx context.Context, style progressStyle, link, traceID string, edit func(string) error) (context.Context, *progressRunner) {
	tracker := progress.New()
	ctx = progress.WithTracker(ctx, tracker)
	r := &progressRunner{
		ctx: ctx, tracker: tracker, style: style, link: link, traceID: traceID, edit: edit,
		started: time.Now(),
		finish:  make(chan struct{}),
		done:    make(chan struct{}),
	}
	go r.loop()
	return ctx, r
}

// stop closes the progress gate and joins the single worker. The worker may be
// inside one Telegram edit, bounded by progressEditTimeout. After stop returns
// the worker cannot write again.
func (r *progressRunner) stop() {
	r.once.Do(func() {
		close(r.finish)
		<-r.done
		if r.edit != nil {
			trace.Log(r.ctx, "progress", "worker joined; handing off to final delivery")
		}
	})
}

// sending stops the worker and, when the user has been waiting long enough to
// see progress, leaves one frame saying that parsing is over. Nothing may write
// while a final edit is in flight, so its time is the parse duration rather than
// a clock that would appear frozen.
func (r *progressRunner) sending() {
	r.stop()
	if r.edit == nil {
		return
	}
	r.parsed = time.Since(r.started)
	r.tracker.Advance(progress.StageSend)
	if time.Since(r.shownAt) < time.Second {
		return // Do not crowd the final edit right after a regular frame.
	}
	r.frameBetweenFinals()
}

// retrying reports that Telegram definitively rejected a final edit and a
// simpler one follows. The session gate drops the frame when the previous final
// might still be applied.
func (r *progressRunner) retrying(attempt int) {
	if r.edit == nil || time.Since(r.shownAt) < progressMinGap {
		return
	}
	defer r.tracker.Begin(progress.Note{Kind: progress.NoteSendRetry, Attempt: attempt})()
	r.frameBetweenFinals()
}

func (r *progressRunner) frameBetweenFinals() {
	if r.halted || time.Since(r.started) < progressInterval || r.ctx.Err() != nil {
		return
	}
	r.send()
}

// send writes one frame and decides whether later ones are still worthwhile.
func (r *progressRunner) send() {
	snapshot := r.tracker.Snapshot()
	elapsed := time.Since(r.started)
	if r.parsed > 0 {
		elapsed = r.parsed
	}
	// Total grows while the thread is discovered; the bar must not move back.
	r.ratio = max(r.ratio, stageRatio(snapshot))
	err := r.edit(progressHTML(r.style, r.ratio, progressStatus(snapshot, elapsed), r.link, r.traceID))
	r.shownAt = time.Now()
	if err == nil || isNotModified(err) {
		r.failures = 0
		return
	}
	r.failures++
	// A rate limit or a rejection will also hit the final edit if we keep
	// writing; a superseded session no longer owns the message.
	_, limited := rateLimitWait(err)
	r.halted = limited || isSessionClosed(err) || editRejected(err) || r.failures >= progressMaxFailures
	if r.halted {
		trace.Log(r.ctx, "progress", "frames halted outcome=%s", botOutcome(0, nil, err))
	}
}

func (r *progressRunner) loop() {
	defer close(r.done)
	timer := time.NewTimer(progressInterval)
	defer timer.Stop()
	var due time.Time
	for {
		select {
		case <-r.finish:
			return
		case <-r.ctx.Done():
			return
		case <-r.tracker.Changed():
			if r.shownAt.IsZero() {
				continue // The first frame already renders the latest state.
			}
			next := r.shownAt.Add(progressMinGap)
			if next.Before(due) {
				due = next
				timer.Reset(max(time.Until(due), 0))
			}
		case <-timer.C:
			// select picks randomly among ready cases; a finished parse must
			// win over a due frame.
			select {
			case <-r.finish:
				return
			case <-r.ctx.Done():
				return
			default:
			}
			r.send()
			if r.halted {
				return
			}
			tick := progressTick
			if time.Since(r.started) >= progressSlowTickAfter {
				tick = progressSlowTick
			}
			due = r.shownAt.Add(tick)
			timer.Reset(tick)
		}
	}
}
