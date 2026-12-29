package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"image"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "golang.org/x/image/webp"

	"xpost/internal/admin"
	"xpost/internal/card"
	"xpost/internal/clientip"
	"xpost/internal/imageutil"
	"xpost/internal/logging"
	"xpost/internal/model"
	"xpost/internal/provider"
	"xpost/internal/service"
	"xpost/internal/telegram"
	"xpost/internal/trace"
	"xpost/internal/translate"
	"xpost/internal/upstream"
)

const (
	maxImageBytes = 8 << 20
	maxHLBytes    = 2 << 20
	cardTTL       = 30 * time.Minute
	failureTTL    = 5 * time.Minute
	// Card caches are bounded by both entry count and total image bytes.
	// Uploads are capped at 8 MiB each, so the byte ceiling is the tighter
	// bound for large web cards; generated cards and covers stay much smaller.
	maxCachedCards         = 100
	maxCardCacheBytes      = 64 << 20
	maxLinkPanels          = 100
	maxLinkPanelCacheBytes = 16 << 20
	maxCovers              = 100
	maxCoverCacheBytes     = 16 << 20
	// defaultCardTimeout is the total wall-clock budget for one card request,
	// including waiting for a render slot, parsing, translation and rendering.
	defaultCardTimeout = 25 * time.Second
	// defaultCardFullTimeout bounds the Full parse before a normal card falls
	// back to quick data. Thumb previews always use quick data directly.
	defaultCardFullTimeout = 10 * time.Second
	userAgent              = "XPost-Go/0.1 (+https://xpost.cloady.io)"
	// articleAPIBudget bounds the title/body translation a translation-only
	// request performs before projecting. The translator caches by source text,
	// so subsequent readers are cheap.
	articleAPIBudget = 25 * time.Second
	// cardArticleBudget leaves room for rendering inside the total card budget.
	cardArticleBudget = 6 * time.Second
	// backgroundFullTimeout bounds the detached quick-path enrichment so a
	// caller that disconnects cannot leave work (or its trace events) running
	// indefinitely.
	backgroundFullTimeout = 2 * time.Minute
	// Bounded admission for public parse/render and media proxy work. Rejecting
	// with 503 when full keeps goroutine/flight maps and upstream fan-out bounded.
	parseAdmissionSlots = 64
	cardAdmissionSlots  = 32
	imageSlots          = 16
	videoSlots          = 8
	maxVideoBytes       = 512 << 20
	videoStreamTimeout  = 5 * time.Minute
)

var (
	botPattern = regexp.MustCompile(`(?i)bot|crawler|spider|slurp|embed|preview|telegram|twitter|facebook|discord|whatsapp|slack|linkedin|meta-externalagent|curl|wget|python-requests|java|okhttp|go-http`)
	hlsURI     = regexp.MustCompile(`URI="([^"]+)"`)
	statusPath = regexp.MustCompile(`^/[A-Za-z0-9_]{1,20}/status/`)
)

type Config struct {
	Port           string
	Build          string
	Version        string
	PublicDir      string
	AllowedHosts   map[string]struct{}
	UpstreamClient *http.Client
	// VideoClient streams long video bodies; it keeps transport timeouts but
	// deliberately has no whole-request Timeout.
	VideoClient           *http.Client
	StartedAt             time.Time
	Tweets                *service.Service
	Translator            *translate.Translator
	Providers             provider.ProviderStore
	Cards                 *card.Renderer
	CardTimeout           time.Duration
	PublicBase            string
	TelegramToken         string
	TelegramBotUsername   string
	TelegramGuestDisabled bool
	Traces                *trace.Store
	DeployLogChat         string
	DeployNotes           string
	// Inline `fy` text translation limits and dedicated worker pool. Zero
	// values fall back to the production defaults in New.
	TrustedProxies                []*net.IPNet
	TelegramTextTranslatePerMin   int
	TelegramTextTranslateWorkers  int
	TelegramTextTranslateQueueLen int

	// Admin surface. AdminPassword empty keeps /admin/* at 404. ProviderStoreErr
	// is surfaced through /admin/api/session instead of preventing startup.
	AdminPassword    string
	ProviderStore    provider.ProviderStore
	ProviderStoreErr error
	ChainTester      admin.ChainTester
	AdminNow         func() time.Time
}

func ConfigFromEnv() Config {
	hosts := map[string]struct{}{}
	for host := range defaultImageHosts() {
		hosts[host] = struct{}{}
	}
	port := env("PORT", "3000")
	adminPassword := admin.PasswordFromEnv()
	var providerStore provider.ProviderStore
	var providerStoreErr error
	if adminPassword != "" {
		if store, err := provider.OpenFromEnv(); err != nil {
			providerStoreErr = err
		} else {
			providerStore = store
		}
	}
	translatorConfig := translate.ConfigFromEnv()
	if providerStore != nil {
		translatorConfig.Providers = providerStore
	}
	translator := translate.New(translatorConfig)
	return Config{
		Port:           port,
		Build:          env("BUILD", "dev"),
		Version:        env("VERSION", "0.1.0"),
		PublicDir:      strings.TrimSpace(os.Getenv("PUBLIC_DIR")),
		AllowedHosts:   hosts,
		UpstreamClient: newUpstreamClient(hosts, 15*time.Second),
		VideoClient:    newUpstreamClient(hosts, 0),
		StartedAt:      time.Now(),
		Translator:     translator,
		Providers:      providerStore,
		Tweets: service.New(service.Config{
			Upstream:   upstream.New(upstream.ConfigFromEnv()),
			Translator: translator,
		}),
		Cards: card.New(card.Config{
			FontFile:         env("FONT_FILE", filepath.Join("..", "assets", "fonts", "PingFangSC-Medium.ttf")),
			SemiboldFile:     env("FONT_FILE_SEMIBOLD", filepath.Join("..", "assets", "fonts", "PingFangSC-Semibold.ttf")),
			EmojiFile:        env("FONT_FILE_EMOJI", filepath.Join("..", "assets", "fonts", "NotoEmoji-Regular.ttf")),
			FallbackFiles:    fallbackFonts(),
			AllowedHosts:     hosts,
			FetchConcurrency: 4,
		}),
		CardTimeout:                   durationEnv("CARD_TIMEOUT_MS", defaultCardTimeout),
		PublicBase:                    env("PUBLIC_ASSET_BASE", env("TELEGRAM_PUBLIC_BASE", "http://127.0.0.1:"+port)),
		TelegramToken:                 strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")),
		TelegramBotUsername:           strings.TrimSpace(os.Getenv("TELEGRAM_BOT_USERNAME")),
		TelegramGuestDisabled:         telegramGuestQueriesDisabled(),
		TrustedProxies:                clientip.ParseTrustedProxies(os.Getenv("TRUSTED_PROXIES")),
		DeployLogChat:                 strings.TrimSpace(os.Getenv("DEPLOY_LOG_CHAT")),
		DeployNotes:                   strings.TrimSpace(os.Getenv("DEPLOY_NOTES")),
		TelegramTextTranslatePerMin:   intEnv("TELEGRAM_TEXT_TRANSLATE_USER_PER_MIN", 6),
		TelegramTextTranslateWorkers:  intEnv("TELEGRAM_TEXT_TRANSLATE_WORKERS", fyTranslateWorkers),
		TelegramTextTranslateQueueLen: intEnv("TELEGRAM_TEXT_TRANSLATE_QUEUE_LEN", fyTranslateQueueLen),

		AdminPassword:    adminPassword,
		ProviderStore:    providerStore,
		ProviderStoreErr: providerStoreErr,
	}
}

func New(cfg Config) http.Handler {
	if cfg.StartedAt.IsZero() {
		cfg.StartedAt = time.Now()
	}
	if cfg.CardTimeout <= 0 {
		cfg.CardTimeout = defaultCardTimeout
	}
	providerStore := cfg.ProviderStore
	if providerStore == nil {
		providerStore = cfg.Providers
	}
	cfg.ProviderStore = providerStore
	cfg.Providers = providerStore
	if cfg.Tweets != nil && cfg.Translator == nil {
		cfg.Translator = cfg.Tweets.Translator()
	}
	if cfg.Translator == nil && cfg.Providers != nil {
		cfg.Translator = translate.New(translate.Config{Providers: cfg.Providers})
	}
	if cfg.Tweets == nil {
		cfg.Tweets = service.New(service.Config{
			Upstream:   upstream.New(upstream.ConfigFromEnv()),
			Translator: cfg.Translator,
			Providers:  cfg.Providers,
		})
	}
	if cfg.Cards == nil {
		cfg.Cards = card.New(card.Config{AllowedHosts: cfg.AllowedHosts})
	}
	if len(cfg.AllowedHosts) == 0 {
		cfg.AllowedHosts = defaultImageHosts()
	}
	if cfg.UpstreamClient == nil {
		cfg.UpstreamClient = newUpstreamClient(cfg.AllowedHosts, 15*time.Second)
	}
	if cfg.VideoClient == nil {
		stream := *cfg.UpstreamClient
		stream.Timeout = 0
		cfg.VideoClient = &stream
	}
	if cfg.Traces == nil {
		cfg.Traces = trace.NewStore(400, 128)
	}
	if cfg.TelegramTextTranslatePerMin <= 0 {
		cfg.TelegramTextTranslatePerMin = 6
	}
	if cfg.TelegramTextTranslateWorkers <= 0 {
		cfg.TelegramTextTranslateWorkers = fyTranslateWorkers
	}
	if cfg.TelegramTextTranslateQueueLen <= 0 {
		cfg.TelegramTextTranslateQueueLen = fyTranslateQueueLen
	}
	tg := telegram.New(telegram.Config{
		Token: cfg.TelegramToken, PublicBase: cfg.PublicBase, BotUsername: cfg.TelegramBotUsername,
		Traces: cfg.Traces, TextTranslatePerMin: cfg.TelegramTextTranslatePerMin,
		DisableGuestQueries: cfg.TelegramGuestDisabled,
		InlineReassertDelay: 2 * time.Second,
	}, cfg.Tweets)
	cfg.Build = sanitizeBuild(cfg.Build)
	s := &server{
		cfg: cfg, translator: cfg.Translator, cards: map[string]*cardEntry{}, flights: map[string]*cardCall{},
		linkPanels: map[string]*cardEntry{}, covers: map[string]coverEntry{},
		readLimit: newReadLimiter(60, 120),
		fails:     map[string]failureEntry{}, telegram: tg, metrics: &serverMetrics{},
		cardSlots:      make(chan struct{}, cardSlots),
		parseAdmission: make(chan struct{}, parseAdmissionSlots),
		cardAdmission:  make(chan struct{}, cardAdmissionSlots),
		imageSlots:     make(chan struct{}, imageSlots),
		videoSlots:     make(chan struct{}, videoSlots),
	}
	s.updates = newUpdateQueue(tg, s.metrics, updateWorkers, updateQueueLen)
	s.fastUpdates = newUpdateQueue(tg, s.metrics, fastUpdateWorkers, fastUpdateQueueLen)
	s.chosen = newUpdateQueue(tg, s.metrics, chosenWorkers, chosenQueueLen)
	s.guestUpdates = newUpdateQueue(tg, s.metrics, guestWorkers, guestQueueLen)
	s.fyTranslate = newUpdateQueue(tg, s.metrics, cfg.TelegramTextTranslateWorkers, cfg.TelegramTextTranslateQueueLen)
	if cfg.TelegramGuestDisabled {
		s.setGuestStatus("disabled")
	}
	if cfg.TelegramToken != "" && cfg.PublicBase != "" {
		go s.configureTelegram(tg)
	} else {
		s.setWebhookStatus("disabled")
	}
	switch {
	case cfg.TelegramToken == "" || cfg.DeployLogChat == "" || cfg.DeployNotes == "":
		s.setDeployStatus("skipped")
	case !strings.HasPrefix(cfg.PublicBase, "https://"):
		s.setDeployStatus("waiting for public base")
	default:
		go s.sendDeployLog(tg)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.health)
	mux.HandleFunc("GET /metrics", s.metricsHandler)
	mux.HandleFunc("GET /api/version", s.version)
	mux.HandleFunc("GET /api/trace/{id}", s.traceGet)
	mux.HandleFunc("GET /api/tweet", s.admitParse(s.limitRead(s.tweet)))
	mux.HandleFunc("GET /api/card/{id}", s.cardGet)
	mux.HandleFunc("GET /api/img", s.image)
	mux.HandleFunc("GET /api/img/{name}", s.image)
	mux.HandleFunc("GET /api/video", s.video)
	mux.HandleFunc("GET /api/video/{name}", s.video)
	mux.HandleFunc("GET /api/hls", s.hls)
	mux.HandleFunc("POST /tg/webhook", s.webhook)
	mux.HandleFunc("GET /status/{id}", s.admitParse(s.tweetPage))
	mux.HandleFunc("GET /{user}/status/{id}", s.admitParse(s.tweetPage))
	mux.HandleFunc("GET /i/article/{id}", s.admitParse(s.articlePage))
	mux.HandleFunc("GET /favicon.ico", s.favicon)
	chainTester := cfg.ChainTester
	if chainTester == nil {
		chainTester = translateChainTester(cfg.ProviderStore)
	}
	adminHandler := admin.New(admin.Config{
		Password:       cfg.AdminPassword,
		PublicBase:     cfg.PublicBase,
		Store:          cfg.ProviderStore,
		StoreErr:       cfg.ProviderStoreErr,
		ChainTester:    chainTester,
		Now:            cfg.AdminNow,
		TrustedProxies: cfg.TrustedProxies,
	})
	mux.HandleFunc("/", s.static)
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/providers", "/admin/providers/":
			s.adminProvidersPage(w, r)
			return
		case "/admin/providers.js", "/admin/providers.css":
			w.Header().Set("x-robots-tag", "noindex, nofollow")
			s.static(w, r)
			return
		}
		if r.URL.Path == "/admin" || strings.HasPrefix(r.URL.Path, "/admin/") {
			adminHandler.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
	return s.log(root)
}

func translateChainTester(store provider.ProviderStore) admin.ChainTester {
	if store == nil {
		return nil
	}
	return admin.ChainTesterFunc(func(ctx context.Context, snapshot *provider.Snapshot, text string) (admin.ChainTestResult, error) {
		result, err := translate.TestChain(ctx, snapshot, text)
		if err != nil {
			return admin.ChainTestResult{}, err
		}
		attempts := make([]admin.ChainAttempt, len(result.Attempts))
		for index, attempt := range result.Attempts {
			attempts[index] = admin.ChainAttempt{
				GroupID: attempt.GroupID, ProviderID: attempt.ProviderID, OK: attempt.OK,
				LatencyMS: attempt.LatencyMS, Category: attempt.Category, ErrorClass: attempt.ErrorClass,
			}
		}
		return admin.ChainTestResult{
			OK: result.OK, ProviderID: result.ProviderID, GroupID: result.GroupID,
			Output: result.Output, LatencyMS: result.LatencyMS,
			Category: result.Category, ErrorClass: result.ErrorClass, Code: result.Code, Attempts: attempts,
		}, nil
	})
}

type server struct {
	cfg            Config
	translator     *translate.Translator
	cardMu         sync.Mutex
	cards          map[string]*cardEntry
	linkPanels     map[string]*cardEntry
	flights        map[string]*cardCall
	covers         map[string]coverEntry
	telegram       *telegram.Handler
	updates        *updateQueue
	fastUpdates    *updateQueue
	chosen         *updateQueue
	guestUpdates   *updateQueue
	fyTranslate    *updateQueue
	metrics        *serverMetrics
	cardSlots      chan struct{}
	parseAdmission chan struct{}
	cardAdmission  chan struct{}
	imageSlots     chan struct{}
	videoSlots     chan struct{}
	// cardFullTimeoutOverride shortens the Full parse budget in tests.
	cardFullTimeoutOverride time.Duration

	tgMu     sync.Mutex
	tgStatus string
	tgAt     time.Time

	webhookMu     sync.Mutex
	webhookStatus string

	guestMu     sync.Mutex
	guestStatus string
	guestReason string

	deployMu     sync.Mutex
	deployStatus string

	readLimit *readLimiter

	failMu sync.Mutex
	fails  map[string]failureEntry

	shellOnce sync.Once
	shell     []byte
	shellErr  error
}

type cardEntry struct {
	image     []byte
	mediaType string
	width     int
	height    int
	at        time.Time
	// Partial parses and quick fallbacks must not populate image caches.
	noStore bool
}

type failureEntry struct {
	err error
	at  time.Time
}

type cardCall struct {
	done  chan struct{}
	entry *cardEntry
	err   error
}

type coverEntry struct {
	image []byte
	at    time.Time
}

// All card cache helpers below expect the caller to hold s.cardMu.

func cardEntriesBytes(entries map[string]*cardEntry) int64 {
	var total int64
	for _, entry := range entries {
		if entry != nil {
			total += int64(len(entry.image))
		}
	}
	return total
}

func getCardCacheEntry(entries map[string]*cardEntry, key string, now time.Time) *cardEntry {
	entry, ok := entries[key]
	if !ok {
		return nil
	}
	if entry == nil || now.Sub(entry.at) >= cardTTL {
		delete(entries, key)
		return nil
	}
	return entry
}

// putCardCacheEntry enforces stable oldest-first eviction under both limits.
// Expired entries are removed first; equal timestamps fall back to key order
// so eviction remains deterministic.
func putCardCacheEntry(entries map[string]*cardEntry, key string, entry *cardEntry, maxEntries int, maxBytes int64, now time.Time) {
	if entry == nil {
		return
	}
	for existingKey, existing := range entries {
		if existing == nil || now.Sub(existing.at) >= cardTTL {
			delete(entries, existingKey)
		}
	}
	entries[key] = entry
	for len(entries) > maxEntries || cardEntriesBytes(entries) > maxBytes {
		victim := ""
		var victimAt time.Time
		for existingKey, existing := range entries {
			if existing == nil {
				victim = existingKey
				break
			}
			if victim == "" || existing.at.Before(victimAt) || (existing.at.Equal(victimAt) && existingKey < victim) {
				victim, victimAt = existingKey, existing.at
			}
		}
		if victim == "" {
			break
		}
		delete(entries, victim)
	}
}

func coverEntriesBytes(entries map[string]coverEntry) int64 {
	var total int64
	for _, entry := range entries {
		total += int64(len(entry.image))
	}
	return total
}

func getCoverCacheEntry(entries map[string]coverEntry, key string, now time.Time) (coverEntry, bool) {
	entry, ok := entries[key]
	if !ok {
		return coverEntry{}, false
	}
	if now.Sub(entry.at) >= cardTTL {
		delete(entries, key)
		return coverEntry{}, false
	}
	return entry, true
}

func putCoverCacheEntry(entries map[string]coverEntry, key string, entry coverEntry, maxEntries int, maxBytes int64, now time.Time) {
	for existingKey, existing := range entries {
		if now.Sub(existing.at) >= cardTTL {
			delete(entries, existingKey)
		}
	}
	entries[key] = entry
	for len(entries) > maxEntries || coverEntriesBytes(entries) > maxBytes {
		victim := ""
		var victimAt time.Time
		for existingKey, existing := range entries {
			if victim == "" || existing.at.Before(victimAt) || (existing.at.Equal(victimAt) && existingKey < victim) {
				victim, victimAt = existingKey, existing.at
			}
		}
		if victim == "" {
			break
		}
		delete(entries, victim)
	}
}

func (s *server) setDeployStatus(status string) {
	s.deployMu.Lock()
	s.deployStatus = status
	s.deployMu.Unlock()
}

func (s *server) getDeployStatus() string {
	s.deployMu.Lock()
	defer s.deployMu.Unlock()
	if s.deployStatus == "" {
		return "unknown"
	}
	return s.deployStatus
}

func (s *server) sendDeployLog(tg *telegram.Handler) {
	build := s.cfg.Build
	sum := sha256.Sum256([]byte(build))
	marker := filepath.Join(os.TempDir(), "xpost-deploy-"+hex.EncodeToString(sum[:8])+".sent")
	if _, err := os.Stat(marker); err == nil {
		s.setDeployStatus("skipped: already sent")
		logging.Debug(context.Background(), "deploy log already sent", "build", build)
		return
	}
	s.setDeployStatus("sending")
	notes := strings.TrimSpace(s.cfg.DeployNotes)
	adminURL := strings.TrimRight(s.cfg.PublicBase, "/") + "/admin/providers"
	adminLine := "AI Provider 管理页：" + adminURL
	if strings.TrimSpace(s.cfg.AdminPassword) == "" {
		adminLine += "（未配置管理员环境变量时返回 404）"
	}
	message := "XPost 部署完成\n" +
		"地址：" + s.cfg.PublicBase + "\n" +
		adminLine + "\n" +
		"build：" + build + "\n\n" +
		"本次更新：\n" + notes
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := tg.SendMessage(ctx, s.cfg.DeployLogChat, message); err != nil {
		s.setDeployStatus("failed: " + tg.ErrorSummary(err))
		logging.Warn(ctx, "deploy log failed", "build", build, "err", err)
		return
	}
	_ = os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339)), 0o600)
	s.setDeployStatus("sent")
	logging.Info(ctx, "deploy log sent", "build", build)
}

func (s *server) setWebhookStatus(status string) {
	s.webhookMu.Lock()
	s.webhookStatus = status
	s.webhookMu.Unlock()
}

func (s *server) getWebhookStatus() string {
	s.webhookMu.Lock()
	defer s.webhookMu.Unlock()
	if s.webhookStatus == "" {
		return "unknown"
	}
	return s.webhookStatus
}

func (s *server) setGuestStatus(status string) {
	s.setGuestState(status, "")
}

func (s *server) setGuestState(status, reason string) {
	s.guestMu.Lock()
	s.guestStatus = status
	s.guestReason = reason
	s.guestMu.Unlock()
}

func (s *server) getGuestStatus() string {
	status, _ := s.getGuestState()
	return status
}

func (s *server) getGuestState() (string, string) {
	s.guestMu.Lock()
	defer s.guestMu.Unlock()
	status := s.guestStatus
	if status == "" {
		status = "unknown"
	}
	return status, s.guestReason
}

func (s *server) configureTelegram(tg *telegram.Handler) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err := tg.SetWebhook(ctx, strings.TrimRight(s.cfg.PublicBase, "/")+"/tg/webhook"); err != nil {
		s.setWebhookStatus("set failed: " + tg.ErrorSummary(err))
		logging.Warn(ctx, "telegram webhook set failed", "err", err)
		return
	}
	info, err := tg.WebhookInfo(ctx)
	if err != nil {
		s.setWebhookStatus("set ok; info failed: " + tg.ErrorSummary(err))
		logging.Warn(ctx, "telegram webhook info failed", "err", err)
	} else {
		last := ""
		if raw, ok := info["last_error_message"].(string); ok {
			last = tg.RedactText(raw)
		}
		if last == "" {
			last = "none"
		}
		s.setWebhookStatus(fmt.Sprintf("url=%v pending=%v last_error=%s", info["url"], info["pending_update_count"], last))
		logging.Info(ctx, "telegram webhook ready", "url", info["url"],
			"pending", info["pending_update_count"], "last_error", last)
	}
	s.configureGuestQueries(tg, ctx)
}

func (s *server) configureGuestQueries(tg *telegram.Handler, ctx context.Context) {
	if s.cfg.TelegramGuestDisabled {
		s.setGuestStatus("disabled")
		return
	}
	supported, err := tg.GuestQueriesSupported(ctx)
	if err != nil {
		logging.Warn(ctx, "telegram guest capability check failed", "error", tg.GuestErrorSummary(err))
	} else if supported {
		s.setGuestStatus("enabled")
		return
	}
	if err := tg.EnableGuestQueries(ctx); err != nil {
		s.setGuestState("failed", "telegram_guest_failed")
		logging.Warn(ctx, "telegram guest enable failed", "error", tg.GuestErrorSummary(err))
		return
	}
	s.setGuestStatus("enabled")
	supported, err = tg.GuestQueriesSupported(ctx)
	if err != nil {
		logging.Warn(ctx, "telegram guest capability check failed", "error", tg.GuestErrorSummary(err))
		return
	}
	if !supported {
		s.setGuestState("disabled", "telegram_guest_disabled")
		logging.Warn(ctx, "telegram guest capability disabled")
	}
}

// healthStatus keeps liveness and readiness separate. ok stays true whenever
// the HTTP handler answers, so existing monitors are unaffected. ready tracks
// the card renderer (the core export/OG surface); degraded lists non-fatal
// subsystem problems, including a failed Telegram webhook setup or deploy log.
func (s *server) healthStatus() (cardReady, ready, degraded bool, reasons []string) {
	reasons = []string{}
	cardReady = s.cfg.Cards != nil && s.cfg.Cards.Ready() == nil
	if !cardReady {
		reasons = append(reasons, "card_not_ready")
	}
	webhook := s.getWebhookStatus()
	switch {
	case strings.HasPrefix(webhook, "set failed"),
		strings.HasPrefix(webhook, "set ok; info failed"):
		reasons = append(reasons, "telegram_webhook_failed")
	default:
		if index := strings.LastIndex(webhook, "last_error="); index >= 0 {
			if last := webhook[index+len("last_error="):]; last != "" && last != "none" && last != "<nil>" {
				reasons = append(reasons, "telegram_webhook_error")
			}
		}
	}
	if strings.HasPrefix(s.getDeployStatus(), "failed") {
		reasons = append(reasons, "deploy_log_failed")
	}
	if status, reason := s.getGuestState(); reason != "" {
		reasons = append(reasons, reason)
	} else if status == "failed" {
		reasons = append(reasons, "telegram_guest_failed")
	}
	ready = cardReady
	degraded = len(reasons) > 0
	return
}

func guestQueueDepth(queue *updateQueue) int {
	if queue == nil {
		return 0
	}
	return queue.depth()
}

func (s *server) health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("cache-control", "no-store")
	cardReady, ready, degraded, reasons := s.healthStatus()
	providerStoreStatus := map[string]any{"ready": false}
	if s.cfg.ProviderStoreErr != nil {
		providerStoreStatus["status"] = "error"
	} else if s.cfg.ProviderStore != nil {
		if snapshot := s.cfg.ProviderStore.Snapshot(); snapshot != nil {
			view := snapshot.View()
			keyCount := 0
			for _, configured := range view.Providers {
				if configured.HasAPIKey {
					keyCount++
				}
			}
			providerStoreStatus = map[string]any{
				"ready": true, "source": view.Source, "revision": view.Revision,
				"providerCount": len(view.Providers), "configuredKeyCount": keyCount,
			}
		}
	}
	fyQueue := 0
	if s.fyTranslate != nil {
		fyQueue = s.fyTranslate.depth()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"name":             "XPost",
		"uptime":           int(time.Since(s.cfg.StartedAt).Seconds()),
		"build":            s.cfg.Build,
		"ready":            ready,
		"degraded":         degraded,
		"degradedReasons":  reasons,
		"cardReady":        cardReady,
		"deployLog":        s.getDeployStatus(),
		"telegramWebhook":  s.getWebhookStatus(),
		"telegramGuest":    s.getGuestStatus(),
		"updateQueue":      s.updates.depth(),
		"inlineQueue":      s.fastUpdates.depth(),
		"chosenQueue":      s.chosen.depth(),
		"guestQueue":       guestQueueDepth(s.guestUpdates),
		"fyTranslateQueue": fyQueue,
		"providerStore":    providerStoreStatus,
	})
}

// traceGet returns the events of one parse. It is unauthenticated by design: the
// id is a 40-bit random token shown only to the person who ran the parse, and the
// events carry counts and error strings, never post text.
func (s *server) traceGet(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" || s.cfg.Traces == nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "not found")
		return
	}
	payload, ok := s.cfg.Traces.Lookup(id)
	if !ok {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "trace expired or unknown")
		return
	}
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.Header().Set("cache-control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func (s *server) version(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"name":      "XPost",
		"version":   s.cfg.Version,
		"build":     s.cfg.Build,
		"startedAt": s.cfg.StartedAt.UTC().Format(time.RFC3339Nano),
		"runtime":   runtime.Version(),
	})
}

func (s *server) tweet(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	raw := strings.TrimSpace(query.Get("url"))
	if raw == "" {
		writeError(w, http.StatusBadRequest, "INVALID_URL", "无法识别推文链接")
		return
	}
	// Every web parse gets its own trace id. The page reads the header and
	// prints it under the card; /api/trace/<id> then shows the same stages as
	// the Telegram path.
	if s.cfg.Traces != nil {
		traceID := s.cfg.Traces.Start()
		r = r.WithContext(s.cfg.Traces.ToContext(r.Context(), traceID))
		w.Header().Set("x-trace-id", traceID)
	}
	quick, refresh := query.Get("quick") == "1", truthy(query.Get("refresh"))
	trace.Log(r.Context(), "web-parse", "quick=%t refresh=%t", quick, refresh)
	id, err := s.cfg.Tweets.Resolve(r.Context(), raw)
	if err != nil {
		writeTweetError(w, r.Context(), err)
		return
	}
	if refresh {
		s.cfg.Tweets.Invalidate(id)
		s.invalidateCards(id)
		trace.Log(r.Context(), "parse-cache", "cache=base/full outcome=refresh")
	}
	view := cardView(r)
	if quick {
		tweet, err := s.cfg.Tweets.Base(r.Context(), id)
		if err != nil {
			writeTweetError(w, r.Context(), err)
			return
		}
		payload := s.cfg.Tweets.Present(tweet, view)
		// An article is translated on the full path only; the quick payload is
		// marked pending so the page asks for the projected full result.
		if service.NeedsMore(tweet, view) || (view.TranslationOnly && tweet.Article != nil) {
			copyTweet := *payload
			copyTweet.TranslationPending = true
			payload = &copyTweet
			traceID := trace.ID(r.Context())
			if !s.tryAdmission(s.parseAdmission) {
				logging.Warn(r.Context(), "background full skipped", "id", id, "reason", "parse queue full")
				writeJSONEtag(w, r, payload)
				return
			}
			go func() {
				defer s.releaseAdmission(s.parseAdmission)
				// The request is done but its trace should still show the
				// completion phase. Reuse the same bounded trace entry instead
				// of allocating a new one; detached work gets its own deadline.
				bgCtx, cancel := context.WithTimeout(context.Background(), backgroundFullTimeout)
				defer cancel()
				if s.cfg.Traces != nil && traceID != "" {
					bgCtx = s.cfg.Traces.ToContext(bgCtx, traceID)
				}
				started := time.Now()
				_, _, err := s.cfg.Tweets.FullWithView(bgCtx, id, view)
				outcome := "ok"
				switch {
				case errors.Is(err, context.DeadlineExceeded):
					outcome = "timeout"
				case errors.Is(err, context.Canceled):
					outcome = "canceled"
				case errors.Is(err, service.ErrNotFound), errors.Is(err, upstream.ErrNotFound):
					outcome = "not_found"
				case err != nil:
					outcome = "error"
				}
				elapsed := time.Since(started).Milliseconds()
				trace.Log(bgCtx, "background-full", "outcome=%s duration_ms=%d", outcome, elapsed)
				if err != nil {
					logging.Warn(bgCtx, "background full failed", "id", id, "outcome", outcome,
						"duration_ms", elapsed)
				}
			}()
		}
		writeJSONEtag(w, r, payload)
		return
	}
	tweet, _, err := s.cfg.Tweets.FullWithView(r.Context(), id, view)
	if err != nil {
		writeTweetError(w, r.Context(), err)
		return
	}
	if view.TranslationOnly && tweet.Article != nil {
		s.cfg.Tweets.TranslateArticleWithin(r.Context(), tweet.Article, articleAPIBudget)
	}
	writeJSONEtag(w, r, s.cfg.Tweets.Present(tweet, view))
}

func writeTweetError(w http.ResponseWriter, ctx context.Context, err error) {
	status, code, message, outcome := tweetError(err)
	trace.Log(ctx, "web-parse", "outcome=%s error_code=%s status=%d", outcome, code, status)
	writeError(w, status, code, message)
}

func tweetError(err error) (status int, code, message, outcome string) {
	switch {
	case errors.Is(err, service.ErrInvalidURL):
		return http.StatusBadRequest, "INVALID_URL", "无法识别推文链接", "invalid_url"
	case errors.Is(err, service.ErrNotFound), errors.Is(err, upstream.ErrNotFound):
		return http.StatusNotFound, "TWEET_NOT_FOUND", "推文不存在或不可见", "not_found"
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "TWEET_TIMEOUT", "解析超时", "timeout"
	case errors.Is(err, context.Canceled):
		return 499, "TWEET_CANCELED", "解析已取消", "canceled"
	default:
		return http.StatusBadGateway, "TWEET_FAILED", "解析失败", "error"
	}
}

func (s *server) traceOG(w http.ResponseWriter, r *http.Request) *http.Request {
	if s.cfg.Traces == nil {
		return r
	}
	id := s.cfg.Traces.Start()
	w.Header().Set("x-trace-id", id)
	return r.WithContext(s.cfg.Traces.ToContext(r.Context(), id))
}

func writeOGParseError(w http.ResponseWriter, ctx context.Context, err error) {
	status, code, message, outcome := tweetError(err)
	trace.Log(ctx, "og-parse", "outcome=%s error_code=%s status=%d", outcome, code, status)
	http.Error(w, message, status)
}

func writeJSONEtag(w http.ResponseWriter, r *http.Request, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ENCODE_FAILED", "响应编码失败")
		return
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	if r.Header.Get("if-none-match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.Header().Set("cache-control", "no-cache")
	w.Header().Set("etag", etag)
	w.Header().Set("x-content-type-options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *server) image(w http.ResponseWriter, r *http.Request) {
	if !s.tryAdmission(s.imageSlots) {
		w.Header().Set("retry-after", "1")
		writeError(w, http.StatusServiceUnavailable, "BUSY", "图片队列已满，请稍后重试")
		return
	}
	defer s.releaseAdmission(s.imageSlots)
	raw := strings.TrimSpace(r.URL.Query().Get("u"))
	if raw == "" {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "missing u")
		return
	}
	target, err := url.Parse(raw)
	if err != nil || target.Scheme != "https" || target.Host == "" {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid image url")
		return
	}
	if !s.allowedHost(target.Hostname()) {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "image host not allowed")
		return
	}
	const attempts = 2
	var lastErr error
	lastStatus := 0
	for _, candidate := range imageTargets(target) {
		for attempt := range attempts {
			req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, candidate.String(), nil)
			if err != nil {
				writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid image url")
				return
			}
			req.Header.Set("User-Agent", userAgent)
			req.Header.Set("Accept", "image/*")
			req.Header.Set("Referer", "https://x.com/")
			resp, err := s.cfg.UpstreamClient.Do(req)
			if err != nil {
				lastErr = err
				continue
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				lastStatus = resp.StatusCode
				resp.Body.Close()
				if resp.StatusCode >= 500 && attempt+1 < attempts {
					continue
				}
				// A missing maxres thumbnail has a smaller known fallback.
				break
			}
			ctype := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("content-type"), ";")[0]))
			if !isImageContentType(ctype) {
				resp.Body.Close()
				lastErr = nil
				break
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
			resp.Body.Close()
			if err != nil || len(body) > maxImageBytes {
				lastErr = err
				if attempt+1 < attempts {
					continue
				}
				break
			}
			serveImage(w, r, body, ctype)
			return
		}
	}
	writeImageFailure(w, imageFailureStatus(lastStatus, lastErr))
}

// serveImage forwards the original bytes. Only older links with an explicit
// page parameter request a slice of a tall image.
func serveImage(w http.ResponseWriter, r *http.Request, body []byte, ctype string) {
	query := r.URL.Query()
	if !query.Has("page") {
		writeImageBody(w, r, body, ctype)
		return
	}
	page, err := strconv.Atoi(strings.TrimSpace(query.Get("page")))
	if err != nil || page < 1 {
		writeImagePageMissing(w)
		return
	}
	_, format, err := imageutil.CheckBytes(body)
	if err != nil {
		writeImageFailure(w, http.StatusBadGateway)
		return
	}
	img, _, err := image.Decode(bytes.NewReader(body))
	if err != nil {
		// Decoders cover JPEG, PNG, GIF and WebP; an unreadable image cannot be
		// sliced, and a wrong whole-image answer would repeat it on every page.
		writeImageFailure(w, http.StatusBadGateway)
		return
	}
	bounds := img.Bounds()
	pages := model.ImagePages(int64(bounds.Dx()), int64(bounds.Dy()))
	if page > pages {
		writeImagePageMissing(w)
		return
	}
	if pages == 1 {
		writeImageBody(w, r, body, ctype)
		return
	}
	slice, sliceType, err := imagePage(img, format, page, pages)
	if err != nil {
		writeImageFailure(w, http.StatusBadGateway)
		return
	}
	writeImageBody(w, r, slice, sliceType)
}

// imagePage cuts one page out of img and re-encodes it. Integer offsets put
// every source row in exactly one slice: row boundaries are page*height/pages,
// so the slices tile the image without a gap or an overlap.
func imagePage(img image.Image, format string, page, pages int) ([]byte, string, error) {
	bounds := img.Bounds()
	top := (page - 1) * bounds.Dy() / pages
	bottom := page * bounds.Dy() / pages
	rect := image.Rect(bounds.Min.X, bounds.Min.Y+top, bounds.Max.X, bounds.Min.Y+bottom)
	slice := cropImage(img, rect)
	var buffer bytes.Buffer
	if format == "jpeg" {
		if err := jpeg.Encode(&buffer, slice, &jpeg.Options{Quality: 90}); err != nil {
			return nil, "", err
		}
		return buffer.Bytes(), "image/jpeg", nil
	}
	// WebP has no encoder in the stdlib or x/image, and a palette or alpha
	// slice should not turn into a lossy JPEG; PNG keeps every pixel.
	if err := png.Encode(&buffer, slice); err != nil {
		return nil, "", err
	}
	return buffer.Bytes(), "image/png", nil
}

// cropImage returns a view of the rect without copying when the decoder
// supports subimages; every decoder the proxy registers does.
func cropImage(img image.Image, rect image.Rectangle) image.Image {
	if sub, ok := img.(interface {
		SubImage(image.Rectangle) image.Image
	}); ok {
		return sub.SubImage(rect)
	}
	cropped := image.NewRGBA(image.Rect(0, 0, rect.Dx(), rect.Dy()))
	draw.Draw(cropped, cropped.Bounds(), img, rect.Min, draw.Src)
	return cropped
}

// writeImagePageMissing answers a page the image does not have. It is never
// cached: a 404 for a page budget mistake would otherwise stick.
func writeImagePageMissing(w http.ResponseWriter) {
	w.Header().Set("cache-control", "no-store")
	writeError(w, http.StatusNotFound, "NOT_FOUND", "image page not found")
}

// writeImageBody sends the bytes with headers Telegram's media fetcher needs.
func writeImageBody(w http.ResponseWriter, r *http.Request, body []byte, ctype string) {
	w.Header().Set("content-type", ctype)
	w.Header().Set("cache-control", "public, max-age=604800, immutable")
	w.Header().Set("x-content-type-options", "nosniff")
	// Explicit length: without it Go streams chunked, and Telegram's media fetcher
	// silently drops chunked image responses (the image then disappears from the
	// rich message while the text still renders).
	w.Header().Set("content-length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// imageTargets adds the mqdefault fallback for a YouTube maxres thumbnail:
// older videos have no maxres image, and hqdefault/sddefault carry baked-in
// 4:3 letterbox bars.
func imageTargets(target *url.URL) []*url.URL {
	if target == nil {
		return nil
	}
	targets := []*url.URL{target}
	if !strings.EqualFold(target.Hostname(), "i.ytimg.com") {
		return targets
	}
	if !strings.HasSuffix(strings.ToLower(target.Path), "/maxresdefault.jpg") {
		return targets
	}
	fallback := *target
	dir := target.Path[:strings.LastIndex(target.Path, "/")+1]
	fallback.Path = dir + "mqdefault.jpg"
	return append(targets, &fallback)
}

func isImageContentType(ctype string) bool {
	switch ctype {
	case "image/png", "image/jpeg", "image/jpg", "image/gif", "image/webp", "image/avif":
		return true
	}
	return false
}

// writeImageFailure reports an unusable upstream image. It must never answer
// 200: Telegram caches a 200 image, and a colour placeholder would then stick
// to the message even after the real cover recovers.
func writeImageFailure(w http.ResponseWriter, status int) {
	w.Header().Set("cache-control", "no-store")
	code := "IMAGE_UPSTREAM_FAILED"
	if status == http.StatusGatewayTimeout {
		code = "IMAGE_TIMEOUT"
	}
	writeError(w, status, code, "image upstream failed")
}

func imageFailureStatus(upstreamStatus int, err error) int {
	if upstreamStatus == http.StatusGatewayTimeout {
		return http.StatusGatewayTimeout
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return http.StatusGatewayTimeout
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return http.StatusGatewayTimeout
		}
	}
	return http.StatusBadGateway
}

func validID(id string) bool {
	if id == "" || len(id) > 20 {
		return false
	}
	for _, char := range id {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func (s *server) cardGet(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !validID(id) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "not found")
		return
	}
	query, queryErr := url.ParseQuery(r.URL.RawQuery)
	var view model.View
	var policy cardPolicy
	root := ""
	if query.Get("panel") == "link" {
		if queryErr != nil {
			writeError(w, http.StatusBadRequest, "INVALID_CARD_OPTIONS", "invalid link panel query")
			return
		}
		policy = linkPanel
		if roots, ok := query["root"]; ok {
			if len(roots) != 1 || !validID(roots[0]) {
				writeError(w, http.StatusBadRequest, "INVALID_ROOT", "invalid root post ID")
				return
			}
			root = roots[0]
		}
		if query.Has("cover") {
			writeError(w, http.StatusBadRequest, "INVALID_CARD_OPTIONS", "link panels do not have a cover variant")
			return
		}
	} else {
		view = cardView(r)
		policy = requestCardPolicy(r)
	}
	entry, err := s.ensureCard(r.Context(), id, view, policy, root)
	if err != nil {
		writeCardError(w, err)
		return
	}
	imageBytes, mediaType := entry.image, entry.mediaType
	if policy != linkPanel && query.Get("cover") == "1" {
		imageBytes, mediaType = s.cover(cardKey(id, view, policy), entry)
	}
	writeCardImage(w, r, imageBytes, mediaType, entry.noStore)
}

func writeCardImage(w http.ResponseWriter, r *http.Request, imageBytes []byte, mediaType string, noStore bool) {
	if noStore {
		// A degraded card is served once and re-rendered on the next request;
		// no ETag/304 may let clients keep the degraded image.
		w.Header().Set("cache-control", "no-store")
	} else {
		sum := sha256.Sum256(imageBytes)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		w.Header().Set("cache-control", "public, max-age=300")
		w.Header().Set("etag", etag)
		if r.Header.Get("if-none-match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Header().Set("content-type", mediaType)
	w.Header().Set("x-content-type-options", "nosniff")
	w.Header().Set("content-length", strconv.Itoa(len(imageBytes)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(imageBytes)
	}
}

// cardView reads the thread-view switches from the query string. Both flags are
// opt-out so the default card keeps the full thread.
func cardView(r *http.Request) model.View {
	query := r.URL.Query()
	flags := strings.ToLower(query.Get("flags"))
	return model.View{
		NoFather:        truthy(query.Get("noFather")) || truthy(query.Get("f")) || strings.Contains(flags, "f"),
		NoSon:           truthy(query.Get("noSon")) || truthy(query.Get("s")) || strings.Contains(flags, "s"),
		TranslationOnly: truthy(query.Get("translationOnly")) || truthy(query.Get("t")) || strings.Contains(flags, "t"),
	}
}

func truthy(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func (s *server) ensureCard(parent context.Context, id string, view model.View, policy cardPolicy, root string) (*cardEntry, error) {
	key := cardKey(id, view, policy)
	cache := s.cards
	maxEntries, maxBytes := maxCachedCards, int64(maxCardCacheBytes)
	if policy == linkPanel {
		cache = s.linkPanels
		maxEntries, maxBytes = maxLinkPanels, int64(maxLinkPanelCacheBytes)
	} else if err := s.cachedFailure(key); err != nil {
		return nil, err
	}

	s.cardMu.Lock()
	if hit := getCardCacheEntry(cache, key, time.Now()); hit != nil {
		s.cardMu.Unlock()
		logging.Debug(parent, "card cache hit", "id", id, "view", viewLabel(view))
		return hit, nil
	}
	if call, ok := s.flights[key]; ok {
		s.cardMu.Unlock()
		waitCtx, cancel := context.WithTimeout(parent, s.cardTimeout())
		defer cancel()
		select {
		case <-call.done:
			return call.entry, call.err
		case <-waitCtx.Done():
			return nil, waitCtx.Err()
		}
	}
	if !s.tryAdmission(s.cardAdmission) {
		s.cardMu.Unlock()
		return nil, errCardBusy
	}
	call := &cardCall{done: make(chan struct{})}
	s.flights[key] = call
	s.cardMu.Unlock()

	// The shared flight is detached from the first caller's cancellation so
	// other waiters can still receive the card. It stays bounded by the total
	// card deadline and releases its slot without that caller.
	opCtx, opCancel := context.WithTimeout(context.WithoutCancel(parent), s.cardTimeout())
	callerCtx, callerCancel := context.WithTimeout(parent, s.cardTimeout())
	defer callerCancel()
	go func() {
		defer opCancel()
		defer s.releaseAdmission(s.cardAdmission)
		if err := s.acquireCardSlot(opCtx); err != nil {
			s.metrics.cardsFailed.Add(1)
			s.cardMu.Lock()
			call.entry, call.err = nil, err
			if s.flights[key] == call {
				delete(s.flights, key)
				close(call.done)
			}
			s.cardMu.Unlock()
			return
		}
		defer s.releaseCardSlot()
		var entry *cardEntry
		var err error
		if policy == linkPanel {
			entry, err = s.renderLinkPanel(opCtx, id, root)
		} else {
			entry, err = s.renderCard(opCtx, id, view, policy)
		}
		if err != nil {
			s.metrics.cardsFailed.Add(1)
			// A later request may have a cached thread with richer metadata for
			// this owner. An earlier miss must not prevent it from rendering.
			if policy != linkPanel {
				s.rememberFailure(key, err)
			}
		} else {
			s.metrics.cardsDone.Add(1)
		}

		s.cardMu.Lock()
		if err == nil && !entry.noStore {
			if existing, ok := cache[key]; ok && existing.at.After(entry.at) {
				entry = existing
			} else {
				putCardCacheEntry(cache, key, entry, maxEntries, maxBytes, time.Now())
			}
		}
		call.entry, call.err = entry, err
		if s.flights[key] == call {
			delete(s.flights, key)
			close(call.done)
		}
		s.cardMu.Unlock()
	}()

	select {
	case <-call.done:
		return call.entry, call.err
	case <-callerCtx.Done():
		if errors.Is(callerCtx.Err(), context.DeadlineExceeded) && parent.Err() == nil {
			// The shared flight uses the same card budget; wait for its cleanup
			// so the slot and flight are released before returning the timeout.
			<-call.done
		}
		return nil, callerCtx.Err()
	}
}

// admitParse bounds concurrent public parse/render requests. When the queue is
// full it rejects immediately instead of growing goroutines and upstream calls.
func (s *server) admitParse(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.tryAdmission(s.parseAdmission) {
			w.Header().Set("retry-after", "1")
			writeError(w, http.StatusServiceUnavailable, "BUSY", "服务繁忙，请稍后重试")
			return
		}
		defer s.releaseAdmission(s.parseAdmission)
		next(w, r)
	}
}

func (s *server) tryAdmission(slots chan struct{}) bool {
	if slots == nil {
		return true
	}
	select {
	case slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *server) releaseAdmission(slots chan struct{}) {
	if slots != nil {
		<-slots
	}
}

func (s *server) clientIP(r *http.Request) string {
	return clientip.FromRequest(r, s.cfg.TrustedProxies)
}

func sanitizeBuild(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 64 {
		return "dev"
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			continue
		}
		return "dev"
	}
	return value
}

func (s *server) cardTimeout() time.Duration {
	if s.cfg.CardTimeout > 0 {
		return s.cfg.CardTimeout
	}
	return defaultCardTimeout
}

func (s *server) cardFullTimeout() time.Duration {
	if s.cardFullTimeoutOverride > 0 {
		return s.cardFullTimeoutOverride
	}
	return defaultCardFullTimeout
}

func (s *server) invalidateCards(id string) {
	s.cardMu.Lock()
	defer s.cardMu.Unlock()
	for key := range s.linkPanels {
		if key == id+string(linkPanel) || strings.HasPrefix(key, id+"#") {
			delete(s.linkPanels, key)
		}
	}
	for key := range s.cards {
		if key == id || strings.HasPrefix(key, id+"#") {
			delete(s.cards, key)
		}
	}
	for key := range s.covers {
		if key == id || strings.HasPrefix(key, id+"#") {
			delete(s.covers, key)
		}
	}
}

type cardPolicy string

const (
	webCard             cardPolicy = ""
	telegramFold        cardPolicy = "#tg"
	telegramNoFold      cardPolicy = "#tg-nofold"
	thumbCard           cardPolicy = "#thumb"
	telegramThumb       cardPolicy = "#tg-thumb"
	telegramNoFoldThumb cardPolicy = "#tg-nofold-thumb"
	linkPanel           cardPolicy = "#link-panel"
)

// isThumb reports whether the request previews the quick card without waiting
// for the Full parse and translation.
func (p cardPolicy) isThumb() bool {
	return p == thumbCard || p == telegramThumb || p == telegramNoFoldThumb
}

// telegramAlbum reports whether the card renders with Telegram's media fold rules.
func (p cardPolicy) telegramAlbum() bool {
	switch p {
	case telegramFold, telegramNoFold, telegramThumb, telegramNoFoldThumb:
		return true
	}
	return false
}

// noFold reports whether link omissions point at the source instead of a fold.
func (p cardPolicy) noFold() bool {
	return p == telegramNoFold || p == telegramNoFoldThumb
}

// Cache keys separate web/OG cards, Telegram fold/fallback cards, quick thumb
// previews and link panels.
func cardKey(id string, view model.View, policy cardPolicy) string {
	if policy == linkPanel {
		// The owner, not the root metadata hint or the view, identifies a panel.
		return id + string(policy)
	}
	if flags := view.Flags(); flags != "" {
		id += "#" + flags
	}
	return id + string(policy)
}

func requestCardPolicy(r *http.Request) cardPolicy {
	query := r.URL.Query()
	thumb := query.Get("thumb") == "1"
	if !strings.EqualFold(strings.TrimSpace(query.Get("telegram")), "album") {
		if thumb {
			return thumbCard
		}
		return webCard
	}
	noFold := query.Get("noFold") == "1"
	if thumb {
		if noFold {
			return telegramNoFoldThumb
		}
		return telegramThumb
	}
	if noFold {
		return telegramNoFold
	}
	return telegramFold
}

func (s *server) cachedFailure(id string) error {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	entry, ok := s.fails[id]
	if !ok {
		return nil
	}
	if time.Since(entry.at) > failureTTL {
		delete(s.fails, id)
		return nil
	}
	return entry.err
}

func (s *server) rememberFailure(id string, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	s.failMu.Lock()
	defer s.failMu.Unlock()
	if len(s.fails) >= 500 {
		for key := range s.fails {
			delete(s.fails, key)
			break
		}
	}
	s.fails[id] = failureEntry{err: err, at: time.Now()}
}

func (s *server) clearFailure(id string) {
	s.failMu.Lock()
	delete(s.fails, id)
	s.failMu.Unlock()
}

// viewLabel names the thread view in one log field.
func viewLabel(view model.View) string {
	if flags := view.Flags(); flags != "" {
		return flags
	}
	return "full"
}

func (s *server) renderCard(ctx context.Context, id string, view model.View, policy cardPolicy) (*cardEntry, error) {
	started := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	quickOnly := policy.isThumb()
	var tweet *model.Tweet
	var err error
	var partial, fallback bool
	if quickOnly {
		// Thumb previews serve quick data directly: translation may take far
		// longer than Telegram's preview fetch allows.
		quickCtx, quickCancel := context.WithTimeout(ctx, 5*time.Second)
		tweet, err = s.cfg.Tweets.CardWithView(quickCtx, id, view)
		quickCancel()
	} else {
		fullCtx, fullCancel := context.WithTimeout(ctx, s.cardFullTimeout())
		tweet, partial, err = s.cfg.Tweets.FullWithView(fullCtx, id, view)
		fullCancel()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				logging.Warn(ctx, "card full parse timed out", "id", id, "err", ctxErr,
					"duration_ms", time.Since(started).Milliseconds())
				return nil, ctxErr
			}
			logging.Warn(ctx, "card full parse failed, falling back", "id", id, "err", err)
			fallback = true
			fallbackCtx, fallbackCancel := context.WithTimeout(ctx, 5*time.Second)
			tweet, err = s.cfg.Tweets.CardWithView(fallbackCtx, id, view)
			fallbackCancel()
		}
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		logging.Warn(ctx, "card parse failed", "id", id, "view", viewLabel(view), "err", err,
			"duration_ms", time.Since(started).Milliseconds())
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		logging.Warn(ctx, "card render timed out before translate", "id", id, "err", err,
			"duration_ms", time.Since(started).Milliseconds())
		return nil, err
	}
	if view.TranslationOnly && tweet.Article != nil && !quickOnly {
		s.cfg.Tweets.TranslateArticleWithin(ctx, tweet.Article, cardArticleBudget)
		if !service.ArticleTranslationComplete(tweet.Article) {
			partial = true
		}
		if err := ctx.Err(); err != nil {
			logging.Warn(ctx, "card render timed out during article translation", "id", id, "err", err,
				"duration_ms", time.Since(started).Milliseconds())
			return nil, err
		}
	}
	tweet = s.cfg.Tweets.Present(tweet, view)
	qrURL := tweet.URL
	if qrURL == "" {
		qrURL = strings.TrimRight(s.cfg.PublicBase, "/") + "/status/" + id
	}
	imageBytes, err := s.cfg.Cards.RenderWithOptions(ctx, tweet, qrURL, card.RenderOptions{
		Standalone:    tweet.Standalone,
		TelegramAlbum: policy.telegramAlbum(),
		NoFold:        policy.noFold(),
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			err = ctxErr
		}
		logging.Warn(ctx, "card render failed", "id", id, "view", viewLabel(view), "err", err,
			"duration_ms", time.Since(started).Milliseconds())
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		logging.Warn(ctx, "card render timed out before encode result", "id", id, "err", err,
			"duration_ms", time.Since(started).Milliseconds())
		return nil, err
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(imageBytes))
	if err != nil {
		logging.Warn(ctx, "card decode failed", "id", id, "bytes", len(imageBytes), "err", err)
		return nil, err
	}
	logging.Info(ctx, "card rendered", "id", id, "view", viewLabel(view),
		"width", config.Width, "height", config.Height, "bytes", len(imageBytes),
		"duration_ms", time.Since(started).Milliseconds())
	return &cardEntry{
		image: imageBytes, mediaType: "image/png", width: config.Width, height: config.Height, at: time.Now(),
		noStore: partial || fallback,
	}, nil
}

func (s *server) renderLinkPanel(ctx context.Context, id, root string) (*cardEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var owner *model.Tweet
	if root == "" {
		root = id
	}
	// A root is a cache hint only; never parse or fetch the root on this path.
	if thread := s.cfg.Tweets.CachedFull(root); thread != nil && thread.ID == root {
		owner = card.LinkPanelOwner(thread, id)
	}
	if owner == nil || owner.LinkCard == nil {
		var err error
		owner, err = s.cfg.Tweets.Base(ctx, id)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if owner == nil || owner.ID != id || owner.Tombstone || owner.LinkCard == nil {
		return nil, service.ErrNotFound
	}
	switch strings.TrimSpace(owner.LinkCard.Kind) {
	case "", "summary", "summary_large_image":
	default:
		return nil, service.ErrNotFound
	}
	imageBytes, err := s.cfg.Cards.RenderLinkPanel(ctx, owner.LinkCard)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			err = ctxErr
		}
		return nil, err
	}
	// A client disconnect or total timeout must not cache a degraded fallback.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &cardEntry{
		image: imageBytes, mediaType: "image/png", width: card.LinkPanelWidth, height: card.LinkPanelHeight, at: time.Now(),
	}, nil
}

func (s *server) cover(id string, entry *cardEntry) ([]byte, string) {
	if entry.noStore {
		// Degraded covers are as short-lived as the card itself.
		cover, err := card.CoverPNG(entry.image)
		if err != nil {
			return entry.image, entry.mediaType
		}
		return cover, "image/png"
	}
	now := time.Now()
	s.cardMu.Lock()
	if hit, ok := getCoverCacheEntry(s.covers, id, now); ok {
		if hit.at.Equal(entry.at) {
			s.cardMu.Unlock()
			return hit.image, "image/png"
		}
		delete(s.covers, id)
	}
	s.cardMu.Unlock()
	cover, err := card.CoverPNG(entry.image)
	if err != nil {
		return entry.image, entry.mediaType
	}
	s.cardMu.Lock()
	putCoverCacheEntry(s.covers, id, coverEntry{image: cover, at: entry.at}, maxCovers, maxCoverCacheBytes, time.Now())
	s.cardMu.Unlock()
	return cover, "image/png"
}

func (s *server) webhook(w http.ResponseWriter, r *http.Request) {
	if s.cfg.TelegramToken == "" || s.telegram == nil {
		logging.Warn(r.Context(), "webhook rejected", "reason", "telegram disabled")
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "invalid webhook secret")
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("x-telegram-bot-api-secret-token")), []byte(s.telegram.Secret())) != 1 {
		logging.Warn(r.Context(), "webhook rejected", "reason", "bad secret")
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "invalid webhook secret")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		logging.Warn(r.Context(), "webhook rejected", "reason", "body read failed", "err", err)
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid body")
		return
	}
	var update map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&update); err != nil {
		logging.Warn(r.Context(), "webhook rejected", "reason", "invalid json", "err", err)
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid json")
		return
	}
	logging.Info(r.Context(), "webhook update", "kind", updateKind(update), "bytes", len(body))
	queue := s.queueFor(update)
	if !queue.submit(update) {
		logging.Warn(r.Context(), "webhook rejected", "reason", "update queue full")
		w.Header().Set("retry-after", "1")
		writeError(w, http.StatusServiceUnavailable, "BUSY", "update queue full")
		return
	}
	w.Header().Set("content-type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

// updateHandler is the slice of the Telegram handler the webhook needs. Keeping
// it narrow makes the panic guard testable without a live bot.
type updateHandler interface {
	Handle(ctx context.Context, update map[string]any) error
}

// runUpdateSafely runs one update in its own goroutine. A panic must not take the
// process down: the webhook has already answered 200, so every later update would
// be lost with the process and the client would never learn about it.
func runUpdateSafely(update map[string]any, handler updateHandler) {
	// The webhook already answered 200, so a long parse is safe; this deadline
	// only bounds a wedged handler.
	runUpdateWithDeadline(update, handler, 240*time.Second)
}

func runUpdateWithDeadline(update map[string]any, handler updateHandler, deadline time.Duration) {
	go handleUpdate(context.Background(), update, handler, deadline, nil)
}

// updateKind names the update type without logging the payload: a message or
// inline query carries user text that must not reach the log.
func updateKind(update map[string]any) string {
	for _, kind := range []string{"callback_query", "chosen_inline_result", "inline_query", "message", "guest_message"} {
		if _, ok := update[kind]; ok {
			return kind
		}
	}
	return "unknown"
}

func (s *server) tweetPage(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !validID(id) {
		http.Error(w, "推文不存在或不可见", http.StatusNotFound)
		return
	}
	user := strings.TrimSpace(r.PathValue("user"))
	if !isBot(r) {
		s.serveShell(w, r, "")
		return
	}
	r = s.traceOG(w, r)
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	tweet, err := s.cfg.Tweets.Full(ctx, id)
	if err != nil {
		writeOGParseError(w, ctx, err)
		return
	}
	canonical := "https://x.com/" + url.PathEscape(firstNonEmpty(user, tweet.Author.ScreenName, "i")) + "/status/" + id
	s.serveShell(w, r, ogMeta(tweet, canonical, s.cfg.PublicBase))
}

func (s *server) articlePage(w http.ResponseWriter, r *http.Request) {
	articleID := strings.TrimSpace(r.PathValue("id"))
	if !validID(articleID) {
		http.Error(w, "长文章不存在", http.StatusNotFound)
		return
	}
	if !isBot(r) {
		s.serveShell(w, r, "")
		return
	}
	r = s.traceOG(w, r)
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	id, err := s.cfg.Tweets.Resolve(ctx, "/i/article/"+articleID)
	if err != nil {
		writeOGParseError(w, ctx, err)
		return
	}
	tweet, err := s.cfg.Tweets.Full(ctx, id)
	if err != nil {
		writeOGParseError(w, ctx, err)
		return
	}
	meta := ogMeta(tweet, "https://x.com/i/article/"+articleID, s.cfg.PublicBase)
	if tweet.Article != nil && tweet.Article.Title != "" {
		meta = ogArticleMeta(tweet, "https://x.com/i/article/"+articleID, s.cfg.PublicBase)
	}
	s.serveShell(w, r, meta)
}

func (s *server) serveShell(w http.ResponseWriter, r *http.Request, meta string) {
	htmlBytes, err := s.loadShell()
	if err != nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "not found")
		return
	}
	page := bytes.ReplaceAll(htmlBytes, []byte("__BUILD__"), []byte(html.EscapeString(s.cfg.Build)))
	if meta != "" {
		if title := metaTitle(meta); title != "" {
			page = bytes.Replace(page, []byte("<title>XPost</title>"), []byte("<title>"+html.EscapeString(title)+"</title>"), 1)
		}
		page = bytes.Replace(page, []byte("</head>"), []byte(meta+"</head>"), 1)
	}
	w.Header().Set("content-type", "text/html; charset=utf-8")
	w.Header().Set("cache-control", "no-cache")
	w.Header().Set("content-length", strconv.Itoa(len(page)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(page)
	}
}

func (s *server) loadShell() ([]byte, error) {
	s.shellOnce.Do(func() {
		if s.cfg.PublicDir == "" {
			s.shellErr = errors.New("public dir not configured")
			return
		}
		s.shell, s.shellErr = os.ReadFile(filepath.Join(s.cfg.PublicDir, "tweet.html"))
	})
	return s.shell, s.shellErr
}

func ogMeta(tweet *model.Tweet, canonical, publicBase string) string {
	name := strings.TrimSpace(tweet.Author.Name)
	if name == "" {
		name = tweet.Author.ScreenName
	}
	description := strings.TrimSpace(tweet.Translation)
	if description == "" {
		description = strings.TrimSpace(tweet.Text)
	}
	description = truncateText(strings.Join(strings.Fields(description), " "), 180)
	title := name + " on X"
	return buildOG(title, description, canonical, absoluteCard(publicBase, tweet.ID), "summary_large_image")
}

func ogArticleMeta(tweet *model.Tweet, canonical, publicBase string) string {
	title := tweet.Article.Title
	description := tweet.Article.PreviewText
	if description == "" {
		description = tweet.Text
	}
	description = truncateText(strings.Join(strings.Fields(description), " "), 180)
	return buildOG(title, description, canonical, absoluteCard(publicBase, tweet.ID), "summary_large_image")
}

func buildOG(title, description, canonical, imageURL, cardType string) string {
	return `<meta property="og:site_name" content="XPost">` +
		`<meta property="og:type" content="article">` +
		`<meta property="og:title" content="` + html.EscapeString(title) + `">` +
		`<meta property="og:description" content="` + html.EscapeString(description) + `">` +
		`<meta property="og:url" content="` + html.EscapeString(canonical) + `">` +
		`<meta property="og:image" content="` + html.EscapeString(imageURL) + `">` +
		`<meta name="twitter:card" content="` + cardType + `">` +
		`<meta name="twitter:title" content="` + html.EscapeString(title) + `">` +
		`<meta name="twitter:description" content="` + html.EscapeString(description) + `">` +
		`<meta name="twitter:image" content="` + html.EscapeString(imageURL) + `">` +
		`<meta name="description" content="` + html.EscapeString(description) + `">` +
		`<link rel="canonical" href="` + html.EscapeString(canonical) + `">` +
		`<meta property="og:locale" content="zh_CN">` +
		`<meta property="og:image:width" content="1080">` +
		`<meta name="color-scheme" content="only dark">` +
		`<meta name="theme-color" content="#0b0f14">`
}

// metaTitle extracts the og:title value for the document title.
func metaTitle(meta string) string {
	const marker = `property="og:title" content="`
	start := strings.Index(meta, marker)
	if start < 0 {
		return ""
	}
	start += len(marker)
	end := strings.Index(meta[start:], `"`)
	if end < 0 {
		return ""
	}
	return html.UnescapeString(meta[start : start+end])
}

func absoluteCard(publicBase, id string) string {
	base := strings.TrimRight(strings.TrimSpace(publicBase), "/")
	if base == "" {
		return "/api/card/" + id
	}
	return base + "/api/card/" + id
}

func truncateText(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit]) + "…"
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func isBot(r *http.Request) bool {
	return botPattern.MatchString(r.Header.Get("user-agent"))
}

func newUpstreamClient(hosts map[string]struct{}, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   8 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 4 || req.URL.Scheme != "https" || !hostAllowed(hosts, req.URL.Hostname()) {
				return fmt.Errorf("media redirect not allowed")
			}
			return nil
		},
	}
}

// adminProvidersPage serves the standalone provider management shell. It is
// public so the page can render its login form, but it carries no data and all
// reads/writes still go through the authenticated /admin/api/* handler.
func (s *server) adminProvidersPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}
	if s.cfg.PublicDir == "" {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "not found")
		return
	}
	file := filepath.Join(s.cfg.PublicDir, "admin", "providers.html")
	if info, err := os.Stat(file); err != nil || info.IsDir() {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "not found")
		return
	}
	w.Header().Set("cache-control", "no-cache")
	w.Header().Set("x-robots-tag", "noindex, nofollow")
	w.Header().Set("x-content-type-options", "nosniff")
	w.Header().Set("x-frame-options", "DENY")
	w.Header().Set("referrer-policy", "no-referrer")
	w.Header().Set("content-security-policy",
		"default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
	http.ServeFile(w, r, file)
}

func (s *server) static(w http.ResponseWriter, r *http.Request) {
	if s.cfg.PublicDir == "" {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "not found")
		return
	}
	requestPath := r.URL.Path
	if strings.HasPrefix(requestPath, "/status/") || strings.HasPrefix(requestPath, "/i/article/") ||
		statusPath.MatchString(requestPath) {
		requestPath = "/tweet.html"
	}
	clean := filepath.Clean("/" + requestPath)
	if strings.Contains(clean, "..") {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid path")
		return
	}
	file := filepath.Join(s.cfg.PublicDir, strings.TrimPrefix(clean, "/"))
	info, err := os.Stat(file)
	if err == nil && info.IsDir() {
		file = filepath.Join(file, "index.html")
	}
	if info, err := os.Stat(file); err != nil || info.IsDir() {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "not found")
		return
	}
	switch strings.ToLower(filepath.Ext(file)) {
	case ".html":
		w.Header().Set("cache-control", "no-cache")
	case ".js", ".css", ".mjs":
		// Versioned by ?v=<build>; revalidate instead of trusting long caches.
		w.Header().Set("cache-control", "no-cache")
	case ".png", ".jpg", ".jpeg", ".webp", ".svg", ".ico", ".woff2":
		w.Header().Set("cache-control", "public, max-age=604800")
	}
	w.Header().Set("x-content-type-options", "nosniff")
	http.ServeFile(w, r, file)
}

func (s *server) allowedHost(host string) bool {
	return hostAllowed(s.cfg.AllowedHosts, host)
}

func hostAllowed(hosts map[string]struct{}, host string) bool {
	host = strings.ToLower(host)
	if _, ok := hosts[host]; ok {
		return true
	}
	for allowed := range hosts {
		if strings.HasSuffix(host, "."+allowed) {
			return true
		}
	}
	return false
}

func (s *server) video(w http.ResponseWriter, r *http.Request) {
	if !s.tryAdmission(s.videoSlots) {
		w.Header().Set("retry-after", "1")
		writeError(w, http.StatusServiceUnavailable, "BUSY", "视频队列已满，请稍后重试")
		return
	}
	defer s.releaseAdmission(s.videoSlots)
	raw := strings.TrimSpace(r.URL.Query().Get("u"))
	target, err := url.Parse(raw)
	if err != nil || target.Scheme != "https" || !s.allowedHost(target.Hostname()) {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "video host not allowed")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), videoStreamTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid video url")
		return
	}
	if rangeValue := r.Header.Get("range"); rangeValue != "" {
		req.Header.Set("range", rangeValue)
	}
	req.Header.Set("user-agent", userAgent)
	req.Header.Set("referer", "https://x.com/")
	resp, err := s.cfg.VideoClient.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", "video fetch failed")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", fmt.Sprintf("video upstream %d", resp.StatusCode))
		return
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("content-type"), ";")[0]))
	if !allowedVideoContentType(contentType) {
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", "video upstream content type not allowed")
		return
	}
	if resp.ContentLength > maxVideoBytes {
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", "video upstream too large")
		return
	}
	for _, header := range []string{"content-type", "content-length", "content-range", "accept-ranges", "etag"} {
		if value := resp.Header.Get(header); value != "" {
			w.Header().Set(header, value)
		}
	}
	w.Header().Set("cache-control", "public, max-age=86400")
	w.Header().Set("x-content-type-options", "nosniff")
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(videoStreamTimeout))
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		written, copyErr := io.Copy(w, io.LimitReader(resp.Body, maxVideoBytes+1))
		if copyErr == nil && written > maxVideoBytes {
			logging.Warn(ctx, "video stream exceeded limit", "bytes", written)
			panic(http.ErrAbortHandler)
		}
	}
}

func allowedVideoContentType(value string) bool {
	switch value {
	case "video/mp4", "video/quicktime", "video/webm", "video/x-m4v":
		return true
	default:
		return false
	}
}

func (s *server) hls(w http.ResponseWriter, r *http.Request) {
	if !s.tryAdmission(s.videoSlots) {
		w.Header().Set("retry-after", "1")
		writeError(w, http.StatusServiceUnavailable, "BUSY", "媒体队列已满，请稍后重试")
		return
	}
	defer s.releaseAdmission(s.videoSlots)
	raw := strings.TrimSpace(r.URL.Query().Get("u"))
	target, err := url.Parse(raw)
	if err != nil || target.Scheme != "https" || !s.allowedHost(target.Hostname()) {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "hls host not allowed")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid hls url")
		return
	}
	req.Header.Set("user-agent", userAgent)
	req.Header.Set("referer", "https://x.com/")
	resp, err := s.cfg.UpstreamClient.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", "hls fetch failed")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", fmt.Sprintf("hls upstream %d", resp.StatusCode))
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxHLBytes+1))
	if err != nil || len(rawBody) > maxHLBytes {
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", "hls playlist too large")
		return
	}
	rewritten := rewriteHLS(string(rawBody), target)
	w.Header().Set("content-type", "application/vnd.apple.mpegurl")
	w.Header().Set("cache-control", "no-store")
	w.Header().Set("x-content-type-options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(rewritten))
	}
}

func rewriteHLS(playlist string, base *url.URL) string {
	rewrite := func(value string) string {
		reference, err := url.Parse(strings.TrimSpace(value))
		if err != nil {
			return value
		}
		absolute := base.ResolveReference(reference)
		if absolute.Scheme != "https" {
			return value
		}
		return "/api/hls?u=" + url.QueryEscape(absolute.String())
	}
	lines := strings.Split(playlist, "\n")
	for index, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			lines[index] = hlsURI.ReplaceAllStringFunc(line, func(match string) string {
				parts := hlsURI.FindStringSubmatch(match)
				if len(parts) != 2 {
					return match
				}
				return `URI="` + rewrite(parts[1]) + `"`
			})
			continue
		}
		lines[index] = rewrite(trimmed)
	}
	return strings.Join(lines, "\n")
}

func (s *server) log(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if !strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/tg/webhook" {
			return
		}
		// The path only: media and tweet URLs live in the query string, and the
		// query can carry a post link or a comment.
		logging.Info(r.Context(), "http request", "method", r.Method, "path", r.URL.Path,
			"status", rec.status, "duration_ms", time.Since(start).Milliseconds())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// writeCardError distinguishes "post does not exist" from "render failed".
var errCardBusy = errors.New("card render queue full")

func writeCardError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errCardBusy):
		w.Header().Set("retry-after", "1")
		writeError(w, http.StatusServiceUnavailable, "BUSY", "导出卡队列已满，请稍后重试")
	case errors.Is(err, service.ErrNotFound), errors.Is(err, upstream.ErrNotFound):
		writeError(w, http.StatusNotFound, "CARD_NOT_FOUND", "推文不存在或不可见")
	case errors.Is(err, context.Canceled):
		writeError(w, http.StatusServiceUnavailable, "CARD_CANCELED", "导出卡生成被中断")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, "CARD_TIMEOUT", "导出卡生成超时")
	default:
		writeError(w, http.StatusBadGateway, "CARD_FAILED", "导出卡生成失败")
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.Header().Set("x-content-type-options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// fallbackFonts lists glyph fallbacks in priority order. FONT_FILE_FALLBACKS
// (comma separated) overrides the list for deployments with extra scripts.
// NotoSansSC comes first: PingFang lacks the CJK middle dot and wave dash, and
// NotoSansKR does not cover them either.
func fallbackFonts() []string {
	if raw := strings.TrimSpace(os.Getenv("FONT_FILE_FALLBACKS")); raw != "" {
		var paths []string
		for _, item := range strings.Split(raw, ",") {
			if item = strings.TrimSpace(item); item != "" {
				paths = append(paths, item)
			}
		}
		return paths
	}
	dir := filepath.Join("..", "assets", "fonts")
	return []string{
		filepath.Join(dir, "NotoSansSC-Medium.ttf"),
		filepath.Join(dir, "NotoSansKR-Regular.ttf"),
		filepath.Join(dir, "NotoSansArabic-Regular.ttf"),
		filepath.Join(dir, "NotoSansThai-Regular.ttf"),
		filepath.Join(dir, "NotoSansDevanagari-Regular.ttf"),
		filepath.Join(dir, "NotoSansKannada-Regular.ttf"),
		filepath.Join(dir, "NotoEmoji-Regular.ttf"),
	}
}

func defaultImageHosts() map[string]struct{} {
	hosts := map[string]struct{}{}
	for _, host := range strings.Split(env("IMAGE_PROXY_HOSTS", "pbs.twimg.com,abs.twimg.com,video.twimg.com,twimg.com,i.ytimg.com"), ",") {
		if host = strings.TrimSpace(strings.ToLower(host)); host != "" {
			hosts[host] = struct{}{}
		}
	}
	return hosts
}

func telegramGuestQueriesDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("TELEGRAM_GUEST_QUERIES"))) {
	case "0", "false", "off", "no":
		return true
	default:
		return false
	}
}

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func intEnv(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

func durationEnv(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	if milliseconds, err := strconv.Atoi(raw); err == nil && milliseconds > 0 {
		return time.Duration(milliseconds) * time.Millisecond
	}
	if duration, err := time.ParseDuration(raw); err == nil && duration > 0 {
		return duration
	}
	return fallback
}
