package telegram

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"xpost/internal/progress"
	"xpost/internal/service"
	"xpost/internal/trace"
	"xpost/internal/translate"
	"xpost/internal/upstream"
)

// telegramServer models one Telegram message. An edit takes effect after its
// latency even when the client has stopped waiting for the answer, which is how
// an abandoned progress edit can land after the final message.
type telegramServer struct {
	mu      sync.Mutex
	shown   string
	history []string
	// edit returns how long this edit takes and an optional rejection.
	edit func(index int, html string) (time.Duration, int, string)
	n    int
}

func (s *telegramServer) handle(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
	if method != "editMessageText" {
		return nil, nil
	}
	html := richHTML(payload)
	s.mu.Lock()
	index := s.n
	s.n++
	s.mu.Unlock()
	var latency time.Duration
	status, description := 0, ""
	if s.edit != nil {
		latency, status, description = s.edit(index, html)
	}
	answer := make(chan *http.Response, 1)
	go func() {
		time.Sleep(latency)
		s.mu.Lock()
		defer s.mu.Unlock()
		if status == 0 && html == s.shown {
			status, description = 400, "Bad Request: message is not modified"
		}
		if status == 0 {
			s.shown = html
			s.history = append(s.history, html)
			answer <- botResponse(req, 200, `{"ok":true,"result":true}`)
			return
		}
		answer <- botResponse(req, status, fmt.Sprintf(`{"ok":false,"description":%q}`, description))
	}()
	select {
	case resp := <-answer:
		return resp, nil
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
}

func (s *telegramServer) current() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shown
}

func (s *telegramServer) frames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(s.history), func(html string) bool { return !isFrame(html) })
}

func isFrame(html string) bool {
	_, ok := botProgress(html)
	return ok
}

func botResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Header: http.Header{"content-type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: req,
	}
}

func chatTarget() deliveryTarget {
	return deliveryTarget{chatID: "42", messageID: "77", kind: "status", id: "123456", link: progressDeliveryLink}
}

func assertNoGates(t *testing.T, h *Handler) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.gates) != 0 {
		t.Fatalf("gates left open: %d", len(h.gates))
	}
}

func TestProgressHTMLShowsStatusElapsedAndFooter(t *testing.T) {
	for _, tc := range []struct {
		snapshot progress.Snapshot
		elapsed  time.Duration
		want     string
	}{
		{progress.Snapshot{Stage: progress.StageFetch}, 7900 * time.Millisecond,
			"<p>正在读取帖子<br/>已用时 7 秒</p>"},
		{progress.Snapshot{Stage: progress.StageFetch, Note: progress.Note{Kind: progress.NoteMirrorRetry, Attempt: 2, Max: 2}}, 12 * time.Second,
			"<p>正在读取帖子<br/>↻ 读取失败，正在重试（第 2/2 次）<br/>已用时 12 秒</p>"},
		{progress.Snapshot{Stage: progress.StageTranslate, Done: 1, Total: 3}, 65 * time.Second,
			"<p>正在翻译（已完成 1/3）<br/>已用时 1 分 05 秒</p>"},
		{progress.Snapshot{Stage: progress.StageSend}, 9 * time.Second,
			"<p>解析完成，正在发送到 Telegram<br/>解析用时 9 秒</p>"},
	} {
		got := progressHTML(progressStyles[0], stageRatio(tc.snapshot), progressStatus(tc.snapshot, tc.elapsed), progressDeliveryLink, "ABCD2345")
		if !strings.Contains(got, "%</p>"+tc.want+`<footer><a href="`+progressDeliveryLink+`">`) ||
			!strings.HasSuffix(got, "<br/>#ABCD2345</footer>") {
			t.Fatalf("frame = %q, want status %q", got, tc.want)
		}
		if _, ok := botProgress(got); !ok {
			t.Fatalf("audit does not recognise frame %q", got)
		}
	}
}

// A slow parse keeps refreshing the elapsed time although nothing else changes,
// and ends on the final message.
func TestElapsedTimeRefreshesWhileWaiting(t *testing.T) {
	ctx, store := progressDeliveryTrace(t)
	synctest.Test(t, func(t *testing.T) {
		server := &telegramServer{}
		h := newProgressDeliveryHandler(&roundTripFake{handle: server.handle}, store, func(context.Context) error {
			time.Sleep(13500 * time.Millisecond)
			return nil
		})
		if err := h.deliver(ctx, chatTarget()); err != nil {
			t.Fatal(err)
		}
		frames := server.frames()
		want := []string{"已用时 2 秒", "已用时 7 秒", "已用时 12 秒", "解析用时 13 秒"}
		if len(frames) != len(want) {
			t.Fatalf("frames = %q, want %d", frames, len(want))
		}
		for index, text := range want {
			if !strings.Contains(frames[index], text) {
				t.Fatalf("frame %d = %q, want %q", index, frames[index], text)
			}
		}
		if !strings.Contains(server.current(), progressDeliveryText) {
			t.Fatalf("last state is not the final message: %q", server.current())
		}
		time.Sleep(time.Minute)
		if got := server.n; got != len(want)+1 {
			t.Fatalf("edits = %d, want none after the final one", got)
		}
		assertNoGates(t, h)
	})
}

// newRetryHandler serves one English post; the mirror and the provider fail on
// demand so the whole path from the failing layer to the frame is exercised.
func newRetryHandler(server *telegramServer, store *trace.Store, mirror, provider func(call int) (time.Duration, int)) *Handler {
	respond := func(calls *int, mu *sync.Mutex, plan func(int) (time.Duration, int), body string) progressDeliveryTransport {
		return func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			*calls++
			call := *calls
			mu.Unlock()
			delay, status := plan(call)
			select {
			case <-time.After(delay):
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			if status != 200 {
				return botResponse(req, status, `{}`), nil
			}
			return botResponse(req, status, body), nil
		}
	}
	var mu sync.Mutex
	var mirrorCalls, providerCalls int
	svc := service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: "https://fx.test", VXBase: "https://vx.test", FXFallback: "https://fx2.test",
			Timeout: 60 * time.Second, Budget: 80 * time.Second, VXFallback: time.Hour,
			HTTPClient: &http.Client{Transport: respond(&mirrorCalls, &mu, mirror,
				`{"status":{"id":"123456","text":"Hello world, this is a longer English post","lang":"en","author":{"name":"Alice","screen_name":"alice"}}}`)},
		}),
		Translator: translate.New(translate.Config{
			Base: "https://provider.test/v1", Key: "k", Model: "m", Timeout: 60 * time.Second,
			Client: &http.Client{Transport: respond(&providerCalls, &mu, provider,
				`{"choices":[{"message":{"content":"你好，世界，这是一条较长的英文帖子"}}]}`)},
		}),
	})
	return New(Config{Token: "test-token", PublicBase: "https://xpost.test", APIBase: "https://telegram.test",
		Client: &http.Client{Transport: &roundTripFake{handle: server.handle}}, Traces: store}, svc)
}

func TestFramesReportStagesAndMirrorRetry(t *testing.T) {
	ctx, store := progressDeliveryTrace(t)
	synctest.Test(t, func(t *testing.T) {
		server := &telegramServer{}
		h := newRetryHandler(server, store,
			func(call int) (time.Duration, int) {
				if call == 1 {
					return 4 * time.Second, 502
				}
				return 6 * time.Second, 200
			},
			func(int) (time.Duration, int) { return 6 * time.Second, 200 })
		if err := h.deliver(ctx, chatTarget()); err != nil {
			t.Fatal(err)
		}
		frames := server.frames()
		for _, want := range []string{"正在读取帖子<br/>已用时", "正在读取帖子<br/>↻ 读取失败，正在重试（第 2/2 次）", "正在翻译<br/>已用时", "解析完成，正在发送"} {
			if !slices.ContainsFunc(frames, func(frame string) bool { return strings.Contains(frame, want) }) {
				t.Fatalf("no frame contains %q: %q", want, frames)
			}
		}
		last := -1
		for _, frame := range frames {
			pct, _ := botProgress(frame)
			if pct < last {
				t.Fatalf("bar moved back: %q", frames)
			}
			last = pct
		}
		if !strings.Contains(server.current(), "你好") {
			t.Fatalf("final = %q", server.current())
		}
		assertNoGates(t, h)
	})
}

// The reported bug: Telegram applies an abandoned progress edit after the final
// message. The repeated final edit must win.
func TestLateProgressEditCannotKeepFinalOverwritten(t *testing.T) {
	for _, inline := range []bool{false, true} {
		t.Run(fmt.Sprintf("inline=%t", inline), func(t *testing.T) {
			ctx, store := progressDeliveryTrace(t)
			synctest.Test(t, func(t *testing.T) {
				server := &telegramServer{edit: func(index int, html string) (time.Duration, int, string) {
					if index == 0 {
						return 9 * time.Second, 0, "" // Abandoned after progressEditTimeout.
					}
					return 100 * time.Millisecond, 0, ""
				}}
				h := newProgressDeliveryHandler(&roundTripFake{handle: server.handle}, store, func(context.Context) error {
					time.Sleep(progressInterval + time.Second)
					return nil
				})
				target := chatTarget()
				if inline {
					h.cfg.InlineReassertDelay = time.Second
					target = deliveryTarget{inlineMessageID: progressDeliveryInline, kind: "status", id: "123456", link: progressDeliveryLink}
				}
				if err := h.deliver(ctx, target); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Minute)
				server.mu.Lock()
				overwritten := slices.IndexFunc(server.history, isFrame) > 0
				server.mu.Unlock()
				if !overwritten {
					t.Fatal("test did not reproduce a late progress edit")
				}
				if isFrame(server.current()) || !strings.Contains(server.current(), progressDeliveryText) {
					t.Fatalf("late progress edit still covers the final message: %q", server.current())
				}
				assertNoGates(t, h)
			})
		})
	}
}

// Whatever the lookup and Telegram latencies are, the message settles on the
// final content. Without lost answers, no frame is ever shown after it.
func TestFinalAlwaysWinsUnderRandomLatency(t *testing.T) {
	ctx, store := progressDeliveryTrace(t)
	for seed := range uint64(300) {
		synctest.Test(t, func(t *testing.T) {
			random := rand.New(rand.NewPCG(seed, 1))
			lossy := seed%2 == 1
			var mu sync.Mutex
			server := &telegramServer{edit: func(int, string) (time.Duration, int, string) {
				mu.Lock()
				defer mu.Unlock()
				limit := 4 * time.Second
				if lossy {
					limit = 12 * time.Second
				}
				return time.Duration(random.Int64N(int64(limit))), 0, ""
			}}
			lookup := time.Duration(random.Int64N(int64(25 * time.Second)))
			h := newProgressDeliveryHandler(&roundTripFake{handle: server.handle}, store, func(context.Context) error {
				time.Sleep(lookup)
				return nil
			})
			// The upstream fake allows 20s per request; retries cover the rest.
			err := h.deliver(ctx, chatTarget())
			time.Sleep(2 * time.Minute)
			if isFrame(server.current()) {
				t.Fatalf("seed %d (err=%v): message settled on progress: %q", seed, err, server.current())
			}
			if !lossy {
				server.mu.Lock()
				first := slices.IndexFunc(server.history, func(html string) bool { return !isFrame(html) })
				late := first >= 0 && slices.ContainsFunc(server.history[first:], isFrame)
				server.mu.Unlock()
				if late {
					t.Fatalf("seed %d: a frame followed the final message", seed)
				}
			}
			assertNoGates(t, h)
		})
	}
}

// After a definitive rejection the message still shows progress, so the retry is
// announced. After an unanswered final edit it must not be: that edit may still
// be applied, and a frame would cover it.
func TestSendRetryFrameOnlyAfterDefinitiveRejection(t *testing.T) {
	for _, tc := range []struct {
		name     string
		first    time.Duration
		status   int
		describe string
		want     bool
	}{
		{"rejected", 4 * time.Second, 400, "Bad Request: failed to get HTTP URL content", true},
		{"unanswered", 40 * time.Second, 0, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, store := progressDeliveryTrace(t)
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				finals := 0
				server := &telegramServer{edit: func(_ int, html string) (time.Duration, int, string) {
					mu.Lock()
					defer mu.Unlock()
					if !isFrame(html) {
						finals++
						if finals == 1 {
							return tc.first, tc.status, tc.describe
						}
					}
					return 50 * time.Millisecond, 0, ""
				}}
				// Refuse the card-only recovery so that the next rich variant follows.
				handle := func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
					if method == "editMessageMedia" {
						return botResponse(req, 400, `{"ok":false,"description":"Bad Request: wrong file"}`), nil
					}
					return server.handle(req, method, payload)
				}
				h := newProgressDeliveryHandler(&roundTripFake{handle: handle}, store, func(context.Context) error {
					time.Sleep(progressInterval + time.Second)
					return nil
				})
				h.cfg.SendAttemptTimeout = 30 * time.Second
				if err := h.deliver(ctx, chatTarget()); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Minute)
				got := slices.ContainsFunc(server.frames(), func(frame string) bool {
					return strings.Contains(frame, "↻ Telegram 未接受，正在简化内容后重发")
				})
				if got != tc.want {
					t.Fatalf("retry frame shown = %t, want %t: %q", got, tc.want, server.frames())
				}
				if finals < 2 || isFrame(server.current()) {
					t.Fatalf("finals = %d, message settled on %q", finals, server.current())
				}
			})
		})
	}
}

// Progress must not use up the quota the final edit needs.
func TestRateLimitStopsProgressFrames(t *testing.T) {
	ctx, store := progressDeliveryTrace(t)
	synctest.Test(t, func(t *testing.T) {
		server := &telegramServer{edit: func(_ int, html string) (time.Duration, int, string) {
			if isFrame(html) {
				return 0, 429, "Too Many Requests: retry after 5"
			}
			return 0, 0, ""
		}}
		h := newProgressDeliveryHandler(&roundTripFake{handle: server.handle}, store, func(context.Context) error {
			time.Sleep(15 * time.Second)
			return nil
		})
		if err := h.deliver(ctx, chatTarget()); err != nil {
			t.Fatal(err)
		}
		if server.n != 2 {
			t.Fatalf("edits = %d, want one limited frame and the final message", server.n)
		}
		assertNoGates(t, h)
	})
}

// Progress keeps the uploaded A2 image of an inline message, and falls back to
// text frames when Telegram refuses the image.
func TestInlineFramesKeepPlaceholderImage(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("refuse=%t", refuse), func(t *testing.T) {
			ctx, store := progressDeliveryTrace(t)
			synctest.Test(t, func(t *testing.T) {
				server := &telegramServer{edit: func(_ int, html string) (time.Duration, int, string) {
					if refuse && strings.HasPrefix(html, placeholderFigure) {
						return 0, 400, "Bad Request: wrong file identifier"
					}
					return 0, 0, ""
				}}
				bot := &roundTripFake{handle: server.handle}
				h := newProgressDeliveryHandler(bot, store, func(context.Context) error {
					time.Sleep(8 * time.Second)
					return nil
				})
				h.placeholderFileID = "file-a2"
				if err := h.Handle(ctx, map[string]any{"chosen_inline_result": map[string]any{
					"result_id": "xpost-s123456", "inline_message_id": progressDeliveryInline, "query": progressDeliveryLink,
				}}); err != nil {
					t.Fatal(err)
				}
				frames := server.frames()
				if len(frames) < 2 {
					t.Fatalf("frames = %q", frames)
				}
				for _, frame := range frames {
					if strings.HasPrefix(frame, placeholderFigure) == refuse {
						t.Fatalf("image in frame = %t, refused = %t: %q", !refuse, refuse, frame)
					}
				}
				first := bot.find("editMessageText")[0].payload
				media, _ := objectOf(first["rich_message"])["media"].([]any)
				if len(media) != 1 || text(objectOf(objectOf(media[0])["media"])["media"]) != "file-a2" {
					t.Fatalf("frame does not attach the uploaded image: %#v", first)
				}
				if final := server.current(); strings.Contains(final, "tg://photo?id=placeholder") || isFrame(final) {
					t.Fatalf("final = %q", final)
				}
			})
		})
	}
}

// An in-place update must not put a progress bar over content the user has.
func TestQuietDeliveryShowsNoProgress(t *testing.T) {
	ctx, store := progressDeliveryTrace(t)
	synctest.Test(t, func(t *testing.T) {
		server := &telegramServer{}
		h := newProgressDeliveryHandler(&roundTripFake{handle: server.handle}, store, func(context.Context) error {
			time.Sleep(15 * time.Second)
			return nil
		})
		target := chatTarget()
		target.quiet = true
		if err := h.deliver(ctx, target); err != nil {
			t.Fatal(err)
		}
		if server.n != 1 {
			t.Fatalf("edits = %d, want only the final one", server.n)
		}
	})
}

// A failed parse is a final state too.
func TestFailureNoticeIsNotOverwrittenByProgress(t *testing.T) {
	ctx, store := progressDeliveryTrace(t)
	synctest.Test(t, func(t *testing.T) {
		server := &telegramServer{edit: func(index int, _ string) (time.Duration, int, string) {
			if index == 0 {
				return 8 * time.Second, 0, ""
			}
			return 50 * time.Millisecond, 0, ""
		}}
		h := newProgressDeliveryHandler(&roundTripFake{handle: server.handle}, store, func(context.Context) error {
			time.Sleep(progressInterval + time.Second)
			return io.ErrUnexpectedEOF
		})
		_ = h.deliver(ctx, chatTarget())
		time.Sleep(time.Minute)
		if got := server.current(); !strings.HasPrefix(got, "<p>❌ ") {
			t.Fatalf("message settled on %q, want the failure notice", got)
		}
		assertNoGates(t, h)
	})
}
