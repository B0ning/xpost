package app

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"xpost/internal/logging"
	"xpost/internal/telegram"
)

const telegramHealthInterval = time.Minute

type subsystemHealth struct {
	State     string     `json:"state"`
	SampledAt *time.Time `json:"sampledAt,omitempty"`
}

func sampledHealth(state string, at time.Time) subsystemHealth {
	if at.IsZero() {
		return subsystemHealth{State: state}
	}
	return subsystemHealth{State: state, SampledAt: &at}
}

func (s *server) telegramHealth() map[string]subsystemHealth {
	webhook, at := s.getWebhookState()
	state := "unavailable"
	switch {
	case webhook == "unknown":
		state = "pending"
	case webhook == "disabled":
		state = "disabled"
	case strings.HasSuffix(webhook, "last_error=none"):
		state = "ready"
	}
	s.guestMu.Lock()
	guest, guestAt := s.guestStatus, s.guestAt
	s.guestMu.Unlock()
	switch guest {
	case "enabled":
		guest = "ready"
	case "":
		guest = "pending"
	case "failed", "unavailable":
		guest = "unavailable"
	}
	return map[string]subsystemHealth{"webhook": sampledHealth(state, at), "guest": sampledHealth(guest, guestAt)}
}

func (s *server) monitorTelegram(ctx context.Context) {
	s.configureTelegramContext(ctx, s.telegram)
	ticker := time.NewTicker(telegramHealthInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.life.admissionClosed:
			return
		case <-ticker.C:
			probe, cancel := context.WithTimeout(ctx, 15*time.Second)
			s.sampleWebhook(probe, s.telegram)
			s.sampleGuest(probe, s.telegram)
			cancel()
		}
	}
}

func (s *server) sampleWebhook(ctx context.Context, tg *telegram.Handler) {
	started := time.Now()
	info, err := tg.WebhookInfo(ctx)
	status, outcome, code, level := "unavailable", "unavailable", "TG_WEBHOOK_INFO", slog.LevelWarn
	if err == nil {
		want := strings.TrimRight(s.cfg.PublicBase, "/") + "/tg/webhook"
		if actual, _ := info["url"].(string); actual == want {
			msg, _ := info["last_error_message"].(string)
			msg = strings.TrimSpace(msg)
			if msg != "" && msg != "none" && msg != "<nil>" {
				status, outcome, code = "configured last_error=reported", "degraded", "TG_WEBHOOK_DELIVERY"
			} else {
				status, outcome, code, level = "configured last_error=none", "ready", "", slog.LevelInfo
			}
		} else {
			status, code = "not_configured", "TG_WEBHOOK_TARGET"
		}
	}
	old := s.getWebhookStatus()
	s.setWebhookStatus(status)
	if old != status {
		logging.Emit(ctx, level, "telegram webhook state", logging.Event{
			Name: "capability", Stage: "telegram_webhook", Outcome: outcome, ErrorCode: code, Duration: time.Since(started),
		}, slog.Bool("deployer_managed", s.cfg.WebhookManaged))
	}
}

func (s *server) sampleGuest(ctx context.Context, tg *telegram.Handler) {
	if s.cfg.TelegramGuestDisabled {
		return
	}
	started := time.Now()
	supported, err := tg.GuestQueriesSupported(ctx)
	status, code, reason, level := "enabled", "", "", slog.LevelInfo
	if err != nil {
		status, code, reason, level = "unavailable", "TG_GUEST_INFO", "telegram_guest_failed", slog.LevelWarn
	} else if !supported {
		status, code, reason, level = "unavailable", "TG_GUEST_DISABLED", "telegram_guest_disabled", slog.LevelWarn
	}
	oldStatus, oldReason := s.getGuestState()
	s.setGuestState(status, reason)
	if oldStatus != status || oldReason != reason {
		logging.Emit(ctx, level, fmt.Sprintf("telegram guest %s", status), logging.Event{
			Name: "capability", Stage: "telegram_guest", Outcome: status, ErrorCode: code, Duration: time.Since(started),
		}, slog.Bool("deployer_managed", s.cfg.WebhookManaged))
	}
}
