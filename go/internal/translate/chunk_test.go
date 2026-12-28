package translate

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func chunkTestTranslator(t *testing.T, handler http.HandlerFunc) (*Translator, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return New(Config{
		Base: server.URL, Key: "k", Model: "m",
		Timeout: 5 * time.Second, Client: server.Client(),
	}), server
}

func chunkFixtureParagraph(tag string, sentences int) string {
	var b strings.Builder
	b.WriteString(tag)
	for i := range sentences {
		fmt.Fprintf(&b, " Clause %d explains how the long note keeps product names, numbers and concrete facts intact.", i)
	}
	return b.String()
}

// fakeChunkTranslation keeps paragraph separators and emits a distinct Chinese
// marker for each source paragraph found in the request.
func fakeChunkTranslation(source string) string {
	parts := strings.Split(source, "\n\n")
	out := make([]string, len(parts))
	for i, part := range parts {
		marker := "附加段落中文译文"
		for n := 1; n <= 8; n++ {
			if strings.Contains(part, fmt.Sprintf("PARA%d", n)) {
				marker = fmt.Sprintf("第 %d 段中文译文", n)
				break
			}
		}
		out[i] = marker + strings.Repeat("译", 120)
	}
	return strings.Join(out, "\n\n")
}

func TestTranslateChunksLongMultiParagraphNote(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []string
		active   atomic.Int32
		maxSeen  atomic.Int32
	)
	translator, _ := chunkTestTranslator(t, func(w http.ResponseWriter, r *http.Request) {
		_, user := decodeTranslationRequest(r)
		mu.Lock()
		requests = append(requests, user)
		mu.Unlock()
		now := active.Add(1)
		for {
			seen := maxSeen.Load()
			if now <= seen || maxSeen.CompareAndSwap(seen, now) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		active.Add(-1)
		writeTranslationJSON(w, fakeChunkTranslation(user))
	})

	var paragraphs []string
	for n := 1; n <= 5; n++ {
		paragraphs = append(paragraphs, chunkFixtureParagraph(fmt.Sprintf("PARA%d", n), 6))
	}
	source := strings.Join(paragraphs, "\n\n")
	if utf8.RuneCountInString(source) < 2*maxTranslationChunkRunes {
		t.Fatalf("fixture too short: %d runes", utf8.RuneCountInString(source))
	}

	got, err := translator.Translate(context.Background(), source)
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	mu.Lock()
	sent := append([]string(nil), requests...)
	mu.Unlock()
	if len(sent) <= 1 {
		t.Fatalf("long note requests = %d, want > 1", len(sent))
	}
	for i, request := range sent {
		if runes := utf8.RuneCountInString(request); runes > maxTranslationChunkRunes {
			t.Fatalf("request %d runes = %d, want <= %d", i, runes, maxTranslationChunkRunes)
		}
	}
	if peak := maxSeen.Load(); peak > translationChunkWorkers || peak < 2 {
		t.Fatalf("peak concurrent chunk requests = %d, want 2..%d", peak, translationChunkWorkers)
	}
	for n := 1; n <= 5; n++ {
		if marker := fmt.Sprintf("第 %d 段中文译文", n); strings.Count(got, marker) != 1 {
			t.Fatalf("joined translation missing marker %q: %q", marker, got)
		}
	}
	if strings.Count(got, "\n\n") != len(paragraphs)-1 {
		t.Fatalf("joined translation paragraph breaks = %d, want %d", strings.Count(got, "\n\n"), len(paragraphs)-1)
	}
	last := -1
	for n := 1; n <= 5; n++ {
		at := strings.Index(got, fmt.Sprintf("第 %d 段中文译文", n))
		if at <= last {
			t.Fatalf("paragraph %d out of order in %q", n, got)
		}
		last = at
	}
}

func translationData(user string) string {
	start := strings.Index(user, sourceDataStart+"\n")
	end := strings.Index(user, "\n"+sourceDataEnd)
	if start < 0 || end < start {
		return ""
	}
	return user[start+len(sourceDataStart)+1 : end]
}

func TestTranslateShortTextUsesSingleRequest(t *testing.T) {
	const source = "GPT-6.3 Astra is finally here."
	const expected = "GPT-6.3 Astra 终于上线了！"
	var calls atomic.Int32
	translator, _ := chunkTestTranslator(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, user := decodeTranslationRequest(r)
		if translationData(user) != source {
			t.Errorf("request source = %q, want %q", translationData(user), source)
		}
		writeTranslationJSON(w, expected)
	})
	got, err := translator.Translate(context.Background(), source)
	if err != nil || got != expected {
		t.Fatalf("Translate = %q, err=%v", got, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("short text requests = %d, want 1", got)
	}
}

func TestTranslateSplitsOverlongSingleParagraph(t *testing.T) {
	t.Run("sentence boundaries", func(t *testing.T) {
		var (
			mu       sync.Mutex
			requests []string
		)
		translator, _ := chunkTestTranslator(t, func(w http.ResponseWriter, r *http.Request) {
			_, user := decodeTranslationRequest(r)
			mu.Lock()
			requests = append(requests, user)
			mu.Unlock()
			var out strings.Builder
			for n := 1; n <= 3; n++ {
				if strings.Contains(user, fmt.Sprintf("SENT%d", n)) {
					fmt.Fprintf(&out, "第%d句中文译文", n)
				}
			}
			out.WriteString(strings.Repeat("中文译", 100))
			writeTranslationJSON(w, out.String())
		})
		clause := strings.Repeat("This sentence explains how the translator keeps product names and numbers intact. ", 4)
		source := "SENT1 " + clause + "SENT2 " + clause + "SENT3 " + clause
		got, err := translator.Translate(context.Background(), source)
		if err != nil {
			t.Fatalf("Translate: %v", err)
		}
		mu.Lock()
		sent := append([]string(nil), requests...)
		mu.Unlock()
		if len(sent) <= 1 {
			t.Fatalf("overlong paragraph requests = %d, want > 1", len(sent))
		}
		for i := range sent {
			sent[i] = translationData(sent[i])
		}
		for i, request := range sent {
			if runes := utf8.RuneCountInString(request); runes > maxTranslationChunkRunes {
				t.Fatalf("request %d runes = %d, want <= %d", i, runes, maxTranslationChunkRunes)
			}
			if !strings.HasSuffix(strings.TrimSpace(request), ".") {
				t.Fatalf("request %d does not end on a sentence boundary: %q", i, request)
			}
		}
		for n := 1; n <= 3; n++ {
			if marker := fmt.Sprintf("第 %d 句中文译文", n); !strings.Contains(got, marker) {
				t.Fatalf("joined translation missing %q: %q", marker, got)
			}
		}
	})

	t.Run("word boundary in one huge sentence", func(t *testing.T) {
		var (
			mu       sync.Mutex
			requests []string
		)
		translator, _ := chunkTestTranslator(t, func(w http.ResponseWriter, r *http.Request) {
			_, user := decodeTranslationRequest(r)
			mu.Lock()
			requests = append(requests, user)
			mu.Unlock()
			writeTranslationJSON(w, strings.Repeat("中", 300))
		})
		words := make([]string, 160)
		for i := range words {
			words[i] = fmt.Sprintf("WORD%03d", i)
		}
		source := strings.Join(words, " ") + "."
		if runes := utf8.RuneCountInString(source); runes <= maxTranslationChunkRunes {
			t.Fatalf("fixture too short: %d runes", runes)
		}
		if _, err := translator.Translate(context.Background(), source); err != nil {
			t.Fatalf("Translate: %v", err)
		}
		mu.Lock()
		sent := append([]string(nil), requests...)
		mu.Unlock()
		if len(sent) <= 1 {
			t.Fatalf("overlong sentence requests = %d, want > 1", len(sent))
		}
		for i, request := range sent {
			request = translationData(request)
			if runes := utf8.RuneCountInString(request); runes > maxTranslationChunkRunes {
				t.Fatalf("request %d runes = %d, want <= %d", i, runes, maxTranslationChunkRunes)
			}
		}
		for i := range sent {
			sent[i] = translationData(sent[i])
		}
		sort.Slice(sent, func(i, j int) bool { return strings.Index(source, sent[i]) < strings.Index(source, sent[j]) })
		if reconstructed := strings.Join(sent, " "); reconstructed != source {
			t.Fatalf("word-boundary chunks lost or split words:\n got=%q\nwant=%q", reconstructed, source)
		}
	})
}

func TestTranslateChunksKeepURLsMentionsAndParagraphBreaks(t *testing.T) {
	const (
		url     = "https://example.com/very/long/path/to/article?utm_source=xpost&ref=1234567890"
		mention = "@alice_dev"
	)
	var (
		mu       sync.Mutex
		requests []string
	)
	translator, _ := chunkTestTranslator(t, func(w http.ResponseWriter, r *http.Request) {
		_, user := decodeTranslationRequest(r)
		mu.Lock()
		requests = append(requests, user)
		mu.Unlock()
		parts := strings.Split(user, "\n\n")
		out := make([]string, len(parts))
		for i, part := range parts {
			placeholders := urlPlaceholderPattern.FindAllString(part, -1)
			meta := metadataPattern.FindAllString(part, -1)
			tokens := append(placeholders, meta...)
			text := "这是保留元数据的中文译文" + strings.Repeat("译", 150)
			if len(tokens) > 0 {
				text += " " + strings.Join(tokens, " ")
			}
			out[i] = text
		}
		writeTranslationJSON(w, strings.Join(out, "\n\n"))
	})
	first := strings.Repeat("word ", 172) + "see " + url + " and " + mention + " for details."
	second := "Second paragraph keeps enough prose to translate cleanly and verify the blank line separator stays in place."
	source := first + "\n\n" + second

	got, err := translator.Translate(context.Background(), source)
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	mu.Lock()
	sent := append([]string(nil), requests...)
	mu.Unlock()
	if len(sent) <= 1 {
		t.Fatalf("requests = %d, want > 1", len(sent))
	}
	urlCount := 0
	mentionCount := 0
	for i, request := range sent {
		if runes := utf8.RuneCountInString(request); runes > maxTranslationChunkRunes {
			t.Fatalf("request %d runes = %d, want <= %d", i, runes, maxTranslationChunkRunes)
		}
		if strings.Contains(request, "https://example.com") {
			t.Fatalf("request %d leaked original url: %q", i, request)
		}
		if strings.Contains(request, "[[XPOST_URL_0]]") {
			urlCount++
		}
		if strings.Contains(request, "@alice") {
			if !strings.Contains(request, mention) {
				t.Fatalf("request %d broke mention: %q", i, request)
			}
			mentionCount++
		}
	}
	if urlCount != 1 || mentionCount != 1 {
		t.Fatalf("url placeholder requests=%d mention requests=%d, want 1/1", urlCount, mentionCount)
	}
	if !strings.Contains(got, url) || !strings.Contains(got, mention) {
		t.Fatalf("joined translation lost metadata: %q", got)
	}
	if strings.Count(got, "\n\n") != 1 {
		t.Fatalf("paragraph break count = %d, want 1: %q", strings.Count(got, "\n\n"), got)
	}
}

func TestTranslateRebalancesShortTailParagraph(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []string
	)
	translator, _ := chunkTestTranslator(t, func(w http.ResponseWriter, r *http.Request) {
		_, user := decodeTranslationRequest(r)
		mu.Lock()
		requests = append(requests, user)
		mu.Unlock()
		writeTranslationJSON(w, strings.Repeat("中文译文", 120))
	})
	long := chunkFixtureParagraph("TAILBASE", 10)
	source := long + "\n\n" + "OpenMouse 1.0.0."
	if runes := utf8.RuneCountInString(source); runes <= maxTranslationChunkRunes {
		t.Fatalf("fixture too short: %d runes", runes)
	}

	got, err := translator.Translate(context.Background(), source)
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if got == "" {
		t.Fatal("Translate returned an empty result")
	}
	mu.Lock()
	sent := append([]string(nil), requests...)
	mu.Unlock()
	if len(sent) != 2 {
		t.Fatalf("requests = %d, want 2 balanced chunks", len(sent))
	}
	for i := range sent {
		sent[i] = translationData(sent[i])
	}
	sort.Slice(sent, func(i, j int) bool { return strings.Index(source, sent[i]) < strings.Index(source, sent[j]) })
	for i, request := range sent {
		runes := utf8.RuneCountInString(request)
		if runes > maxTranslationChunkRunes {
			t.Fatalf("request %d runes = %d, want <= %d", i, runes, maxTranslationChunkRunes)
		}
		if runes < minTranslationChunkRunes {
			t.Fatalf("request %d runes = %d, want >= %d (short tail not rebalanced): %q",
				i, runes, minTranslationChunkRunes, request)
		}
	}
	if strings.Contains(sent[0], "OpenMouse") || !strings.Contains(sent[1], "OpenMouse") ||
		!strings.Contains(sent[1], "explains") {
		t.Fatalf("tail paragraph was not merged/rebalanced into the previous chunk: %q / %q", sent[0], sent[1])
	}
}

func TestTranslateRebalancesShortLeadingParagraph(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []string
	)
	translator, _ := chunkTestTranslator(t, func(w http.ResponseWriter, r *http.Request) {
		_, user := decodeTranslationRequest(r)
		mu.Lock()
		requests = append(requests, user)
		mu.Unlock()
		writeTranslationJSON(w, strings.Repeat("中文译文", 120))
	})
	opening := strings.Repeat("Opening note. ", 14)
	source := opening + "\n\n" + chunkFixtureParagraph("LEAD", 8)
	if runes := utf8.RuneCountInString(source); runes <= maxTranslationChunkRunes {
		t.Fatalf("fixture too short: %d runes", runes)
	}
	if _, err := translator.Translate(context.Background(), source); err != nil {
		t.Fatalf("Translate: %v", err)
	}
	mu.Lock()
	sent := append([]string(nil), requests...)
	mu.Unlock()
	if len(sent) != 2 {
		t.Fatalf("requests = %d, want 2 balanced chunks", len(sent))
	}
	for i, request := range sent {
		if runes := utf8.RuneCountInString(request); runes < minTranslationChunkRunes || runes > maxTranslationChunkRunes {
			t.Fatalf("request %d runes = %d, want %d..%d", i, runes, minTranslationChunkRunes, maxTranslationChunkRunes)
		}
	}
}

func TestTranslateChunkFailureCancelsSiblings(t *testing.T) {
	paragraph := strings.Repeat("alpha beta gamma delta epsilon zeta eta theta iota kappa. ", 9)
	source := "FAILCHUNK " + paragraph + "\n\n" + "PARA2 " + paragraph + "\n\n" + "PARA3 " + paragraph

	var started atomic.Int32
	nonFailStarted := make(chan struct{}, 2)
	canceled := make(chan struct{}, 2)
	translator, _ := chunkTestTranslator(t, func(w http.ResponseWriter, r *http.Request) {
		_, user := decodeTranslationRequest(r)
		started.Add(1)
		if strings.Contains(user, "FAILCHUNK") {
			for range 2 {
				select {
				case <-nonFailStarted:
				case <-time.After(2 * time.Second):
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		nonFailStarted <- struct{}{}
		<-r.Context().Done()
		canceled <- struct{}{}
	})

	got, err := translator.Translate(context.Background(), source)
	if !errors.Is(err, ErrAllProvidersFailed) {
		t.Fatalf("Translate err = %v, want all_providers_failed", err)
	}
	if got != "" {
		t.Fatalf("failed chunked translation returned partial output %q", got)
	}
	if calls := started.Load(); calls != 3 {
		t.Fatalf("started requests = %d, want 3", calls)
	}
	for i := range 2 {
		select {
		case <-canceled:
		case <-time.After(3 * time.Second):
			t.Fatalf("sibling chunk %d was not canceled", i)
		}
	}
}
