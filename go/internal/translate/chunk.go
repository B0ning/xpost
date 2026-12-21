package translate

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	// maxTranslationChunkRunes keeps each upstream request well below the
	// gateway's ~30s body-size cliff: a 3.2k-character note split into ~900
	// character chunks finishes in a handful of seconds per request.
	maxTranslationChunkRunes = 900
	// minTranslationChunkRunes avoids an isolated short tail whose rendering
	// may be too short for the per-chunk Chinese-output validation.
	minTranslationChunkRunes = 400
	// translationChunkWorkers matches the article translator's concurrency cap.
	translationChunkWorkers = 3
)

// paragraphBreakPattern matches a blank line while preserving the exact
// separator so reassembled translations keep the original paragraph layout.
var paragraphBreakPattern = regexp.MustCompile(`\r?\n[ \t]*(?:\r?\n)+`)

type chunkAtom struct {
	text string
	sep  string
}

// translate splits long source text into bounded chunks, translates them with
// bounded concurrency and rejoins the results with the original separators.
// Text that already fits in one chunk keeps the exact single-request path.
func (e *providerEngine) translate(ctx context.Context, value string) (string, error) {
	chunks, separators, trailing := splitTranslationChunks(value)
	if len(chunks) <= 1 {
		return e.translateSingle(ctx, value)
	}
	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make([]string, len(chunks))
	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
		sem      = make(chan struct{}, translationChunkWorkers)
	)
	for index := range chunks {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-childCtx.Done():
				return
			}
			defer func() { <-sem }()
			if childCtx.Err() != nil {
				return
			}
			chunk := chunks[index]
			if !hasChunkProse(chunk) {
				// Metadata-only fragments (links, mentions, hashtags) carry no
				// prose to translate and must not be rejected by output checks.
				results[index] = chunk
				return
			}
			output, err := e.translateSingle(childCtx, chunk)
			if err != nil {
				errOnce.Do(func() {
					firstErr = err
					cancel()
				})
				return
			}
			results[index] = output
		}(index)
	}
	wg.Wait()
	if firstErr != nil {
		return "", firstErr
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var out strings.Builder
	for index, result := range results {
		if index > 0 {
			out.WriteString(separators[index-1])
		}
		out.WriteString(result)
	}
	out.WriteString(trailing)
	return out.String(), nil
}

func hasChunkProse(chunk string) bool {
	prose := strings.TrimSpace(stripMetadata(chunk))
	for _, r := range prose {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// splitTranslationChunks returns chunks plus the separator between consecutive
// chunks and any trailing whitespace after the last chunk. Each chunk stays at
// or below maxTranslationChunkRunes unless a single protected token (URL or
// mention) is itself longer than the limit, and a tiny tail is rebalanced into
// the previous chunk instead of becoming an isolated fragment.
func splitTranslationChunks(value string) ([]string, []string, string) {
	if utf8.RuneCountInString(value) <= maxTranslationChunkRunes {
		return []string{value}, nil, ""
	}
	atoms := translationAtoms(value)
	if len(atoms) == 0 {
		return []string{value}, nil, ""
	}
	var (
		groups  [][]chunkAtom
		current []chunkAtom
		curLen  int
	)
	for _, atom := range atoms {
		if atom.text == "" {
			continue
		}
		atomRunes := utf8.RuneCountInString(atom.text)
		if len(current) == 0 {
			current = append(current, atom)
			curLen = atomRunes
			continue
		}
		seamRunes := utf8.RuneCountInString(current[len(current)-1].sep)
		if curLen+seamRunes+atomRunes <= maxTranslationChunkRunes {
			current = append(current, atom)
			curLen += seamRunes + atomRunes
			continue
		}
		groups = append(groups, current)
		current = []chunkAtom{atom}
		curLen = atomRunes
	}
	if len(current) > 0 {
		groups = append(groups, current)
	}
	if len(groups) <= 1 {
		return []string{value}, nil, ""
	}
	groups = rebalanceShortGroups(groups)
	chunks := make([]string, len(groups))
	separators := make([]string, 0, len(groups)-1)
	for index, group := range groups {
		chunks[index] = renderChunkAtoms(group)
		if index+1 < len(groups) {
			separators = append(separators, group[len(group)-1].sep)
		}
	}
	lastGroup := groups[len(groups)-1]
	trailing := lastGroup[len(lastGroup)-1].sep
	return chunks, separators, trailing
}

// rebalanceShortGroups merges or evenly re-splits a short chunk with its
// neighbour so no isolated short fragment is sent for translation. Short
// fragments are prone to output validation rejecting a rendering as an English
// echo, and they waste requests.
func rebalanceShortGroups(groups [][]chunkAtom) [][]chunkAtom {
	for len(groups) > 1 {
		short := -1
		for index, group := range groups {
			if chunkAtomsRunes(group) < minTranslationChunkRunes {
				short = index
				break
			}
		}
		if short < 0 {
			return groups
		}
		leftIndex := short - 1
		rightIndex := short
		if leftIndex < 0 {
			leftIndex, rightIndex = 0, 1
		}
		combined := make([]chunkAtom, 0, len(groups[leftIndex])+len(groups[rightIndex]))
		combined = append(combined, groups[leftIndex]...)
		combined = append(combined, groups[rightIndex]...)
		var replacement [][]chunkAtom
		if chunkAtomsRunes(combined) <= maxTranslationChunkRunes {
			replacement = [][]chunkAtom{combined}
		} else {
			left, right, ok := chooseBalancedCut(combined)
			if !ok || !balancedEnough(left, right) {
				refined := make([]chunkAtom, 0, len(combined)*2)
				for _, atom := range combined {
					refined = append(refined, splitAtomFiner(atom)...)
				}
				if refinedLeft, refinedRight, refinedOK := chooseBalancedCut(refined); refinedOK {
					left, right, ok = refinedLeft, refinedRight, true
				}
			}
			if !ok || !balancedEnough(left, right) {
				return groups
			}
			replacement = [][]chunkAtom{left, right}
		}
		next := make([][]chunkAtom, 0, len(groups)-1)
		next = append(next, groups[:leftIndex]...)
		next = append(next, replacement...)
		next = append(next, groups[rightIndex+1:]...)
		groups = next
	}
	return groups
}

func balancedEnough(left, right []chunkAtom) bool {
	return len(left) > 0 && len(right) > 0 &&
		chunkAtomsRunes(left) >= minTranslationChunkRunes &&
		chunkAtomsRunes(right) >= minTranslationChunkRunes
}

func chooseBalancedCut(atoms []chunkAtom) ([]chunkAtom, []chunkAtom, bool) {
	if len(atoms) < 2 {
		return nil, nil, false
	}
	best := -1
	bestDiff := -1
	for cut := 1; cut < len(atoms); cut++ {
		leftRunes := chunkAtomsRunes(atoms[:cut])
		rightRunes := chunkAtomsRunes(atoms[cut:])
		if leftRunes > maxTranslationChunkRunes || rightRunes > maxTranslationChunkRunes {
			continue
		}
		diff := leftRunes - rightRunes
		if diff < 0 {
			diff = -diff
		}
		if best < 0 || diff < bestDiff {
			best = cut
			bestDiff = diff
		}
	}
	if best < 0 {
		return nil, nil, false
	}
	left := append([]chunkAtom(nil), atoms[:best]...)
	right := append([]chunkAtom(nil), atoms[best:]...)
	return left, right, true
}

func renderChunkAtoms(atoms []chunkAtom) string {
	var out strings.Builder
	for index, atom := range atoms {
		if index > 0 {
			out.WriteString(atoms[index-1].sep)
		}
		out.WriteString(atom.text)
	}
	return out.String()
}

func chunkAtomsRunes(atoms []chunkAtom) int {
	return utf8.RuneCountInString(renderChunkAtoms(atoms))
}

func translationAtoms(value string) []chunkAtom {
	var atoms []chunkAtom
	appendParagraph := func(text, sep string) {
		if text == "" {
			if sep != "" && len(atoms) > 0 {
				atoms[len(atoms)-1].sep += sep
			}
			return
		}
		atoms = append(atoms, splitParagraphAtoms(text, sep)...)
	}
	prev := 0
	for _, match := range paragraphBreakPattern.FindAllStringIndex(value, -1) {
		appendParagraph(value[prev:match[0]], value[match[0]:match[1]])
		prev = match[1]
	}
	appendParagraph(value[prev:], "")
	return atoms
}

func splitParagraphAtoms(text, paragraphSep string) []chunkAtom {
	if utf8.RuneCountInString(text) <= maxTranslationChunkRunes {
		return []chunkAtom{{text: text, sep: paragraphSep}}
	}
	return splitTextAtoms(text, paragraphSep, maxTranslationChunkRunes)
}

func splitAtomFiner(atom chunkAtom) []chunkAtom {
	if utf8.RuneCountInString(atom.text) <= maxTranslationChunkRunes/2 {
		return []chunkAtom{atom}
	}
	return splitTextAtoms(atom.text, atom.sep, maxTranslationChunkRunes/2)
}

func splitTextAtoms(text, finalSep string, limit int) []chunkAtom {
	runes := []rune(text)
	protected := protectedRuneMask(text)
	var sentences []chunkAtom
	start := 0
	i := 0
	appendSentence := func(cut int) {
		if cut <= start {
			return
		}
		bodyText, trailing := splitTrailingSpace(string(runes[start:cut]))
		if bodyText == "" {
			if len(sentences) > 0 {
				sentences[len(sentences)-1].sep += trailing
			}
			start = cut
			return
		}
		sentences = append(sentences, chunkAtom{text: bodyText, sep: trailing})
		start = cut
	}
	for i < len(runes) {
		if protected[i] {
			i++
			continue
		}
		r := runes[i]
		switch {
		case r == '\n' || r == '\r':
			j := i + 1
			for j < len(runes) && unicode.IsSpace(runes[j]) {
				j++
			}
			appendSentence(j)
			i = j
		case isSentenceStop(r) && (i+1 == len(runes) || unicode.IsSpace(runes[i+1])):
			j := i + 1
			for j < len(runes) && unicode.IsSpace(runes[j]) {
				j++
			}
			appendSentence(j)
			i = j
		default:
			i++
		}
	}
	appendSentence(len(runes))
	if len(sentences) == 0 {
		return []chunkAtom{{text: text, sep: finalSep}}
	}
	sentences[len(sentences)-1].sep += finalSep

	var atoms []chunkAtom
	for _, sentence := range sentences {
		if utf8.RuneCountInString(sentence.text) <= limit {
			atoms = append(atoms, sentence)
			continue
		}
		words := splitWords(sentence.text)
		if len(words) == 0 {
			atoms = append(atoms, sentence)
			continue
		}
		words[len(words)-1].sep += sentence.sep
		var expanded []wordPart
		for _, word := range words {
			expanded = append(expanded, splitLongWord(word, limit)...)
		}
		atoms = append(atoms, groupWords(expanded, limit)...)
	}
	return atoms
}

func isSentenceStop(r rune) bool {
	switch r {
	case '.', '!', '?', '。', '！', '？':
		return true
	}
	return false
}

// protectedRuneMask marks URL, mention, hashtag and cashtag spans so chunk
// boundaries never fall inside them.
func protectedRuneMask(text string) []bool {
	mask := make([]bool, utf8.RuneCountInString(text))
	protect := func(startByte, endByte int) {
		start := utf8.RuneCountInString(text[:startByte])
		end := start + utf8.RuneCountInString(text[startByte:endByte])
		for i := start; i < end && i < len(mask); i++ {
			mask[i] = true
		}
	}
	for _, span := range urlSpansIn(text) {
		protect(span.start, span.end)
	}
	for _, span := range metadataPattern.FindAllStringIndex(text, -1) {
		protect(span[0], span[1])
	}
	return mask
}

func splitTrailingSpace(value string) (string, string) {
	runes := []rune(value)
	cut := len(runes)
	for cut > 0 && unicode.IsSpace(runes[cut-1]) {
		cut--
	}
	return string(runes[:cut]), string(runes[cut:])
}

type wordPart struct {
	text string
	sep  string
}

func splitWords(text string) []wordPart {
	runes := []rune(text)
	protected := protectedRuneMask(text)
	var words []wordPart
	prefix := ""
	start := 0
	i := 0
	for i < len(runes) {
		if unicode.IsSpace(runes[i]) && !protected[i] {
			wsStart := i
			for i < len(runes) && unicode.IsSpace(runes[i]) && !protected[i] {
				i++
			}
			space := string(runes[wsStart:i])
			if wsStart > start {
				words = append(words, wordPart{text: prefix + string(runes[start:wsStart]), sep: space})
				prefix = ""
			} else if len(words) > 0 {
				words[len(words)-1].sep += space
			} else {
				prefix += space
			}
			start = i
			continue
		}
		i++
	}
	if start < len(runes) {
		words = append(words, wordPart{text: prefix + string(runes[start:])})
	}
	return words
}

func splitLongWord(word wordPart, limit int) []wordPart {
	runes := []rune(word.text)
	if len(runes) <= limit {
		return []wordPart{word}
	}
	protected := protectedRuneMask(word.text)
	var parts []wordPart
	start := 0
	for start < len(runes) {
		end := start + limit
		if end >= len(runes) {
			break
		}
		if protected[end-1] && protected[end] {
			end--
			for end > start && protected[end-1] {
				end--
			}
			if end == start {
				// A single protected token longer than the limit stays atomic.
				for end < len(runes) && protected[end] {
					end++
				}
				if end == start {
					end = start + limit
				}
			}
		}
		parts = append(parts, wordPart{text: string(runes[start:end])})
		start = end
	}
	if start < len(runes) {
		parts = append(parts, wordPart{text: string(runes[start:])})
	}
	if len(parts) > 0 {
		parts[len(parts)-1].sep = word.sep
	}
	return parts
}

func groupWords(words []wordPart, limit int) []chunkAtom {
	if len(words) == 0 {
		return nil
	}
	var atoms []chunkAtom
	current := words[0].text
	currentSep := words[0].sep
	currentRunes := utf8.RuneCountInString(current)
	for _, word := range words[1:] {
		wordRunes := utf8.RuneCountInString(word.text)
		seamRunes := utf8.RuneCountInString(currentSep)
		if currentRunes+seamRunes+wordRunes <= limit {
			current += currentSep + word.text
			currentRunes += seamRunes + wordRunes
			currentSep = word.sep
			continue
		}
		atoms = append(atoms, chunkAtom{text: current, sep: currentSep})
		current = word.text
		currentRunes = wordRunes
		currentSep = word.sep
	}
	atoms = append(atoms, chunkAtom{text: current, sep: currentSep})
	return atoms
}
