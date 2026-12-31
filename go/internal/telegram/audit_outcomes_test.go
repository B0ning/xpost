package telegram

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"xpost/internal/logging"
)

func TestFailureNoticeClassifiesDeterministicEditFailure(t *testing.T) {
	handler, fake := newTestHandler(t)
	fake.reject = func(method string, _ map[string]any) bool {
		return method == "editMessageText"
	}
	session := handler.newSession("inline:notice-failed")
	defer session.release(handler)
	handler.failure(context.Background(), deliveryTarget{
		inlineMessageID: "inline:notice-failed", kind: "status", id: "123456",
	}, "测试失败", session)
	if got := session.noticeOutcome(); got != "failed" {
		t.Fatalf("failure notice outcome = %q, want failed", got)
	}
}

func TestIgnoredTelegramUpdatesUseIgnoredOutcome(t *testing.T) {
	handler, _ := newTestHandler(t)
	for name, update := range map[string]map[string]any{
		"invalid callback": {"callback_query": map[string]any{"id": "cb", "data": "not-a-parse"}},
		"missing chosen inline": {"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "query": "https://x.com/alice/status/123456",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			err, outcome := handler.HandleWithOutcome(context.Background(), update)
			if !errors.Is(err, ErrUpdateIgnored) || outcome != "ignored" {
				t.Fatalf("HandleWithOutcome = (%v, %q), want ignored", err, outcome)
			}
		})
	}
}

func TestHelpSendFailurePropagates(t *testing.T) {
	handler, fake := newTestHandler(t)
	fake.reject = func(method string, _ map[string]any) bool {
		return method == "sendMessage"
	}
	err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": 9, "chat": map[string]any{"id": 42, "type": "private"},
			"from": map[string]any{"id": 42, "is_bot": false}, "text": "/help",
		},
	})
	if err == nil {
		t.Fatal("/help send failure was swallowed")
	}
}

func TestGuestRejectAnswerFailureIsNotReportedCompleted(t *testing.T) {
	env := newReplyTestEnv(t)
	env.fake.guestResponse = `{"ok":false,"error_code":400,"description":"Bad Request: query is too old"}`
	trigger := guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername,
		replyTarget("1001", "-1001", "https://example.com/not-a-post"))
	err, outcome := env.handler.HandleWithOutcome(context.Background(), guestUpdate("1550", "guest-reject-failed", trigger))
	if !errors.Is(err, errGuestRejectFailed) || outcome != "guest_reject_failed" {
		t.Fatalf("HandleWithOutcome = (%v, %q), want guest rejection failure", err, outcome)
	}
	if calls := guestCalls(env.fake); len(calls) != 1 || calls[0].method != "answerGuestQuery" {
		t.Fatalf("guest rejection answer calls = %#v", calls)
	}
}

func TestUnsupportedReplyDedupReportsReplay(t *testing.T) {
	env := newReplyTestEnv(t)
	trigger := replyMessage("2301", "42", "private", "1001", "comment")
	withReply(trigger, replyTarget("1001", "42", "not a link"))
	if err, outcome := env.handler.HandleWithOutcome(context.Background(), map[string]any{
		"update_id": "800", "message": trigger,
	}); err != nil || outcome != "completed" {
		t.Fatalf("first unsupported reply = (%v, %q)", err, outcome)
	}
	err, outcome := env.handler.HandleWithOutcome(context.Background(), map[string]any{
		"update_id": "801", "message": trigger,
	})
	if !errors.Is(err, ErrUpdateReplay) || outcome != "replayed" {
		t.Fatalf("duplicate unsupported reply = (%v, %q), want replayed", err, outcome)
	}
}

func TestDuplicateCallbackAndChosenReportReplay(t *testing.T) {
	handler, _ := newTestHandler(t)
	callback := map[string]any{
		"callback_query": map[string]any{
			"id": "cb-replay", "data": "parse:status:123456", "inline_message_id": "im-cb-replay",
		},
	}
	if err, outcome := handler.HandleWithOutcome(context.Background(), map[string]any{
		"update_id": "900", "callback_query": callback["callback_query"],
	}); err != nil || outcome != "completed" {
		t.Fatalf("first callback = (%v, %q)", err, outcome)
	}
	if err, outcome := handler.HandleWithOutcome(context.Background(), map[string]any{
		"update_id": "901", "callback_query": callback["callback_query"],
	}); !errors.Is(err, ErrUpdateReplay) || outcome != "replayed" {
		t.Fatalf("duplicate callback = (%v, %q), want replayed", err, outcome)
	}

	chosen := map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "inline_message_id": "im-chosen-replay",
			"query": "https://x.com/alice/status/123456",
		},
	}
	if err, outcome := handler.HandleWithOutcome(context.Background(), map[string]any{
		"update_id": "902", "chosen_inline_result": chosen["chosen_inline_result"],
	}); err != nil || outcome != "completed" {
		t.Fatalf("first chosen = (%v, %q)", err, outcome)
	}
	if err, outcome := handler.HandleWithOutcome(context.Background(), map[string]any{
		"update_id": "903", "chosen_inline_result": chosen["chosen_inline_result"],
	}); !errors.Is(err, ErrUpdateReplay) || outcome != "replayed" {
		t.Fatalf("duplicate chosen = (%v, %q), want replayed", err, outcome)
	}
}

func TestDuplicateTextTranslateChosenReportsReplay(t *testing.T) {
	env := newReplyTestEnv(t)
	hash := textTranslateHash("hello")
	chosen := map[string]any{
		"result_id": "xpost-t." + hash, "inline_message_id": "im-fy-replay", "query": "hello",
		"from": map[string]any{"id": "42"},
	}
	if err, outcome := env.handler.HandleWithOutcome(context.Background(), map[string]any{
		"update_id": "904", "chosen_inline_result": chosen,
	}); err != nil || outcome != "completed" {
		t.Fatalf("first text translation = (%v, %q)", err, outcome)
	}
	if err, outcome := env.handler.HandleWithOutcome(context.Background(), map[string]any{
		"update_id": "905", "chosen_inline_result": chosen,
	}); !errors.Is(err, ErrUpdateReplay) || outcome != "replayed" {
		t.Fatalf("duplicate text translation = (%v, %q), want replayed", err, outcome)
	}
}

func TestTraceBindingRejectionIsStructured(t *testing.T) {
	previous := logging.Default()
	t.Setenv(logging.LevelEnv, "info")
	var logs bytes.Buffer
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	handler, _ := newTestHandler(t)
	if err := handler.Handle(context.Background(), map[string]any{
		"callback_query": map[string]any{
			"id": "cb-lineage", "data": "parse:status:123456.ABCDEFGH", "inline_message_id": "im-lineage",
		},
	}); err != nil && !errors.Is(err, ErrUpdateIgnored) && !errors.Is(err, ErrUpdateReplay) {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), `"event":"trace_lineage"`) ||
		!strings.Contains(logs.String(), `"reason":"binding_missing"`) {
		t.Fatalf("trace rejection was not logged: %s", logs.String())
	}
}
