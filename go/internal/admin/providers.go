package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"xpost/internal/provider"
)

type updateProvidersRequest struct {
	ExpectedRevision *uint64                  `json:"expectedRevision,omitempty"`
	Providers        []provider.ProviderInput `json:"providers"`
	Groups           []provider.Group         `json:"groups"`
}

type providerTestRequest struct {
	Text string `json:"text,omitempty"`
}

type providerModelsRequest struct{}

func (r *providerModelsRequest) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields == nil || len(fields) != 0 {
		return errors.New("body must be an empty JSON object")
	}
	return nil
}

type providerModelsEntry struct {
	ID *string `json:"id"`
}

type providerModelsEnvelope struct {
	Data *[]providerModelsEntry `json:"data"`
}

type chainTestRequest struct {
	Text string `json:"text"`
}

type chatCompletionResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

func (h *Handler) handleProvidersGet(w http.ResponseWriter, r *http.Request, started time.Time) {
	if _, ok := h.requireSession(w, r, started); !ok {
		return
	}
	snapshot, ok := h.snapshotOrError(w, started)
	if !ok {
		return
	}
	w.Header().Set("ETag", revisionETag(snapshot.Revision()))
	writeJSON(w, http.StatusOK, providersPayload(snapshot))
}

func (h *Handler) handleProvidersPut(w http.ResponseWriter, r *http.Request, started time.Time) {
	if !h.requireJSON(w, r, started) || !h.requireOrigin(w, r, started) {
		return
	}
	session, ok := h.requireSession(w, r, started)
	if !ok || !h.requireCSRF(w, r, started, session.csrf) {
		return
	}
	var request updateProvidersRequest
	if !h.decodeBody(w, r, &request, false, started) {
		return
	}
	expected, ok := parseExpectedRevision(w, r, started, request.ExpectedRevision)
	if !ok {
		return
	}
	if err := assignMissingIDs(&request); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ID_GENERATION_FAILED", "internal", started)
		return
	}
	current, ok := h.snapshotOrError(w, started)
	if !ok {
		return
	}
	snapshot, err := h.cfg.Store.Save(r.Context(), provider.ConfigInput{
		Providers: request.Providers,
		Groups:    request.Groups,
	}, expected)
	if err != nil {
		var validation *provider.ValidationError
		switch {
		case errors.As(err, &validation):
			problems := sanitizeValidationProblems(validation.Problems, current, request.Providers)
			writeAPIError(w, http.StatusBadRequest, "INVALID_CONFIG", "validation", started, problems...)
		case errors.Is(err, provider.ErrRevisionConflict):
			if latest := h.cfg.Store.Snapshot(); latest != nil {
				w.Header().Set("ETag", revisionETag(latest.Revision()))
			}
			writeAPIError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "revision", started)
		default:
			code := storeErrorCode(err)
			if code == "STORE_UNAVAILABLE" {
				writeAPIError(w, http.StatusInternalServerError, "SAVE_FAILED", "persistence", started)
			} else {
				writeAPIError(w, http.StatusServiceUnavailable, code, "persistence", started)
			}
		}
		return
	}
	w.Header().Set("ETag", revisionETag(snapshot.Revision()))
	writeJSON(w, http.StatusOK, providersPayload(snapshot))
}

func parseExpectedRevision(w http.ResponseWriter, r *http.Request, started time.Time, body *uint64) (uint64, bool) {
	var expected *uint64
	if body != nil {
		value := *body
		expected = &value
	}
	if raw := strings.TrimSpace(r.Header.Get("If-Match")); raw != "" {
		value, ok := parseIfMatchRevision(raw)
		if !ok {
			writeAPIError(w, http.StatusBadRequest, "INVALID_IF_MATCH", "request", started)
			return 0, false
		}
		if expected != nil && *expected != value {
			writeAPIError(w, http.StatusBadRequest, "PRECONDITION_MISMATCH", "request", started)
			return 0, false
		}
		expected = &value
	}
	if expected == nil {
		writeAPIError(w, http.StatusPreconditionRequired, "PRECONDITION_REQUIRED", "request", started)
		return 0, false
	}
	return *expected, true
}

func parseIfMatchRevision(raw string) (uint64, bool) {
	value := strings.TrimSpace(raw)
	if strings.HasPrefix(value, "W/") {
		value = strings.TrimSpace(value[2:])
	}
	value = strings.Trim(value, `"`)
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "rev-")
	if value == "" {
		return 0, false
	}
	revision, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, false
	}
	return revision, true
}

func revisionETag(revision uint64) string {
	return `"rev-` + strconv.FormatUint(revision, 10) + `"`
}

func assignMissingIDs(request *updateProvidersRequest) error {
	for index := range request.Providers {
		if strings.TrimSpace(request.Providers[index].ID) == "" {
			id, err := provider.NewID()
			if err != nil {
				return err
			}
			request.Providers[index].ID = id
		}
	}
	for index := range request.Groups {
		if strings.TrimSpace(request.Groups[index].ID) == "" {
			id, err := provider.NewID()
			if err != nil {
				return err
			}
			request.Groups[index].ID = id
		}
	}
	return nil
}

func providersPayload(snapshot *provider.Snapshot) ProvidersResponse {
	view := snapshot.View()
	return ProvidersResponse{
		SchemaVersion:  view.SchemaVersion,
		Revision:       view.Revision,
		Source:         view.Source,
		Providers:      view.Providers,
		Groups:         view.Groups,
		EffectiveChain: effectiveChain(snapshot),
	}
}

func effectiveChain(snapshot *provider.Snapshot) []ChainStep {
	byID := map[string]provider.Provider{}
	for _, item := range snapshot.Providers() {
		byID[item.ID] = item
	}
	seen := map[string]bool{}
	steps := make([]ChainStep, 0)
	for _, group := range snapshot.Groups() {
		if !group.Enabled {
			continue
		}
		for _, id := range group.ProviderIDs {
			item, ok := byID[id]
			if !ok || !item.Enabled || seen[id] {
				continue
			}
			seen[id] = true
			steps = append(steps, ChainStep{
				GroupID: group.ID, GroupName: group.Name,
				ProviderID: item.ID, ProviderName: item.Name, Model: item.Model,
			})
		}
	}
	return steps
}

func sanitizeValidationProblems(problems []string, snapshot *provider.Snapshot, inputs []provider.ProviderInput) []string {
	secrets := make([]string, 0)
	if snapshot != nil {
		for _, item := range snapshot.Config().Providers {
			if key := strings.TrimSpace(item.APIKey); key != "" {
				secrets = append(secrets, key)
			}
		}
	}
	for _, input := range inputs {
		if input.APIKey != nil {
			if key := strings.TrimSpace(*input.APIKey); key != "" {
				secrets = append(secrets, key)
			}
		}
	}
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	sanitized := make([]string, len(problems))
	for index, problem := range problems {
		if snapshot != nil {
			problem = snapshot.Sanitize(problem)
		}
		for _, secret := range secrets {
			problem = strings.ReplaceAll(problem, secret, "[redacted]")
		}
		sanitized[index] = problem
	}
	return sanitized
}

func (h *Handler) handleProviderTest(w http.ResponseWriter, r *http.Request, started time.Time, id string) {
	if !h.requireJSON(w, r, started) || !h.requireOrigin(w, r, started) {
		return
	}
	session, ok := h.requireSession(w, r, started)
	if !ok || !h.requireCSRF(w, r, started, session.csrf) {
		return
	}
	snapshot, ok := h.snapshotOrError(w, started)
	if !ok {
		return
	}
	item, found := snapshot.Provider(id)
	if !found {
		writeAPIError(w, http.StatusNotFound, "PROVIDER_NOT_FOUND", "not_found", started)
		return
	}
	var request providerTestRequest
	if !h.decodeBody(w, r, &request, true, started) {
		return
	}
	text := strings.TrimSpace(request.Text)
	if text == "" {
		text = DefaultProviderTestText
	}
	if utf8.RuneCountInString(text) > MaxProviderTestRunes || hasControl(text) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "request", started)
		return
	}
	if allowed, wait := h.testLimiter.allow(clientIP(r), h.now().UTC()); !allowed {
		h.writeRateLimited(w, wait, started)
		return
	}
	writeJSON(w, http.StatusOK, h.runProviderTest(r.Context(), snapshot, item, text))
}

func (h *Handler) handleProviderModels(w http.ResponseWriter, r *http.Request, started time.Time, id string) {
	if !h.requireJSON(w, r, started) || !h.requireOrigin(w, r, started) {
		return
	}
	session, ok := h.requireSession(w, r, started)
	if !ok || !h.requireCSRF(w, r, started, session.csrf) {
		return
	}
	snapshot, ok := h.snapshotOrError(w, started)
	if !ok {
		return
	}
	item, found := snapshot.Provider(id)
	if !found {
		writeAPIError(w, http.StatusNotFound, "PROVIDER_NOT_FOUND", "not_found", started)
		return
	}
	var request providerModelsRequest
	if !h.decodeBody(w, r, &request, true, started) {
		return
	}
	if allowed, wait := h.testLimiter.allow(clientIP(r), h.now().UTC()); !allowed {
		h.writeRateLimited(w, wait, started)
		return
	}
	result, category := h.runProviderModels(r.Context(), snapshot, item)
	if category != "" {
		status := http.StatusBadGateway
		if category == "timeout" {
			status = http.StatusGatewayTimeout
		}
		writeAPIError(w, status, "MODELS_FETCH_FAILED", category, started)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) runProviderModels(parent context.Context, snapshot *provider.Snapshot, item provider.Provider) (result ProviderModelsResponse, category string) {
	started := time.Now()
	result = ProviderModelsResponse{ProviderID: item.ID, Models: make([]string, 0)}
	defer func() {
		result.LatencyMS = time.Since(started).Milliseconds()
		if result.LatencyMS < 0 {
			result.LatencyMS = 0
		}
	}()

	timeout := h.providerModelsTimeout
	if item.Timeout() > 0 && item.Timeout() < timeout {
		timeout = item.Timeout()
	}
	if timeout <= 0 {
		timeout = DefaultProviderModelsTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, provider.ModelsURL(item.BaseURL), nil)
	if err != nil {
		return result, "network"
	}
	request.Header.Set("Accept", "application/json")
	if item.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+item.APIKey)
	}
	client := provider.NewHTTPClient(snapshot.AllowPrivateBase(), timeout)
	response, err := client.Do(request)
	if err != nil {
		return result, classifyProviderError(err, parent, ctx)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return result, classifyProviderStatus(response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(MaxProviderModelsResponseBytes)+1))
	if err != nil {
		return result, classifyProviderError(err, parent, ctx)
	}
	if len(body) > MaxProviderModelsResponseBytes {
		return result, "invalid_response"
	}

	var envelope providerModelsEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Data == nil {
		return result, "invalid_response"
	}
	seen := make(map[string]bool, len(*envelope.Data))
	for _, entry := range *envelope.Data {
		if entry.ID == nil {
			return result, "invalid_response"
		}
		id := strings.TrimSpace(*entry.ID)
		if id == "" || hasControl(id) || utf8.RuneCountInString(id) > provider.MaxModelLength {
			continue
		}
		// Never reflect a configured credential even if an upstream echoes it
		// back inside a model id.
		if snapshot.Sanitize(id) != id {
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		result.Models = append(result.Models, id)
	}
	result.Count = len(result.Models)
	return result, ""
}

func (h *Handler) runProviderTest(parent context.Context, snapshot *provider.Snapshot, item provider.Provider, text string) ProviderTestResponse {
	started := time.Now()
	result := ProviderTestResponse{ProviderID: item.ID, Model: item.Model}
	timeout := h.providerTestTimeout
	if item.Timeout() > 0 && item.Timeout() < timeout {
		timeout = item.Timeout()
	}
	if timeout <= 0 {
		timeout = DefaultProviderTestTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	payload, err := json.Marshal(map[string]any{
		"model": item.Model,
		"messages": []map[string]string{
			{"role": "system", "content": "Translate into natural Chinese. Output only the translation."},
			{"role": "user", "content": text},
		},
		"temperature": item.Temperature,
		"stream":      false,
	})
	if err != nil {
		result.LatencyMS = time.Since(started).Milliseconds()
		result.Code, result.Category = "PROVIDER_TEST_FAILED", "invalid_response"
		return result
	}
	endpoint := strings.TrimRight(item.BaseURL, "/") + "/chat/completions"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		result.LatencyMS = time.Since(started).Milliseconds()
		result.Code, result.Category = "PROVIDER_TEST_FAILED", "network"
		return result
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	if item.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+item.APIKey)
	}
	client := provider.NewHTTPClient(snapshot.AllowPrivateBase(), timeout)
	response, err := client.Do(request)
	result.LatencyMS = time.Since(started).Milliseconds()
	if err != nil {
		result.Code, result.Category = "PROVIDER_TEST_FAILED", classifyProviderError(err, parent, ctx)
		return result
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		result.Code, result.Category = "PROVIDER_TEST_FAILED", classifyProviderStatus(response.StatusCode)
		return result
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	result.LatencyMS = time.Since(started).Milliseconds()
	if err != nil || len(body) > 1<<20 {
		result.Code, result.Category = "PROVIDER_TEST_FAILED", "invalid_response"
		return result
	}
	var parsed chatCompletionResponse
	if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Choices) == 0 ||
		strings.TrimSpace(parsed.Choices[0].Message.Content) == "" {
		result.Code, result.Category = "PROVIDER_TEST_FAILED", "invalid_response"
		return result
	}
	result.OK = true
	result.Code, result.Category = "OK", "ok"
	return result
}

func classifyProviderStatus(status int) string {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "auth"
	case http.StatusTooManyRequests:
		return "rate_limited"
	default:
		return "http_error"
	}
}

func classifyProviderError(err error, parent, attempt context.Context) string {
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(parent.Err(), context.DeadlineExceeded) ||
		errors.Is(attempt.Err(), context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(parent.Err(), context.Canceled) ||
		errors.Is(attempt.Err(), context.Canceled) {
		return "canceled"
	}
	return "network"
}

func (h *Handler) handleChainTest(w http.ResponseWriter, r *http.Request, started time.Time) {
	if !h.requireJSON(w, r, started) || !h.requireOrigin(w, r, started) {
		return
	}
	session, ok := h.requireSession(w, r, started)
	if !ok || !h.requireCSRF(w, r, started, session.csrf) {
		return
	}
	var request chainTestRequest
	if !h.decodeBody(w, r, &request, false, started) {
		return
	}
	text := strings.TrimSpace(request.Text)
	if text == "" || utf8.RuneCountInString(text) > MaxChainTextRunes || hasControl(text) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "request", started)
		return
	}
	snapshot, ok := h.snapshotOrError(w, started)
	if !ok {
		return
	}
	if h.cfg.ChainTester == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "CHAIN_TESTER_UNAVAILABLE", "unavailable", started)
		return
	}
	if allowed, wait := h.testLimiter.allow(clientIP(r), h.now().UTC()); !allowed {
		h.writeRateLimited(w, wait, started)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.chainTestTimeout)
	defer cancel()
	result, err := h.cfg.ChainTester.TestChain(ctx, snapshot, text)
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
			writeAPIError(w, http.StatusGatewayTimeout, "CHAIN_TEST_TIMEOUT", "timeout", started)
		case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
			writeAPIError(w, http.StatusBadGateway, "CHAIN_TEST_CANCELED", "canceled", started)
		default:
			writeAPIError(w, http.StatusBadGateway, "CHAIN_TEST_FAILED", "upstream", started)
		}
		return
	}
	result.Output = truncateRunes(snapshot.Sanitize(result.Output), MaxChainOutputRunes)
	result.ErrorClass = snapshot.Sanitize(result.ErrorClass)
	if result.Category == "" {
		if result.OK {
			result.Category = "ok"
		} else {
			result.Category = "error"
		}
	}
	if result.Code == "" {
		if result.OK {
			result.Code = "OK"
		} else {
			result.Code = "CHAIN_TEST_FAILED"
		}
	}
	if result.LatencyMS < 0 {
		result.LatencyMS = 0
	}
	for index := range result.Attempts {
		result.Attempts[index].ErrorClass = snapshot.Sanitize(result.Attempts[index].ErrorClass)
		if result.Attempts[index].LatencyMS < 0 {
			result.Attempts[index].LatencyMS = 0
		}
		if result.Attempts[index].Category == "" {
			if result.Attempts[index].OK {
				result.Attempts[index].Category = "ok"
			} else {
				result.Attempts[index].Category = "error"
			}
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return string(runes[:limit])
}

func hasControl(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}
