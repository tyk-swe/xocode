package searchtext

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

type Query struct {
	Raw        string
	Normalized string
	Quoted     bool
	Tokens     []string
}

func ParseQuery(raw string) Query {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return Query{}
	}

	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		inner := trimmed[1 : len(trimmed)-1]
		if !strings.ContainsRune(inner, '"') {
			normInner := Normalize(inner)
			if normInner == "" {
				return Query{Raw: trimmed, Quoted: true}
			}
			return Query{
				Raw:        trimmed,
				Normalized: normInner,
				Quoted:     true,
				Tokens:     []string{normInner},
			}
		}
	}

	parts := splitQueryTerms(trimmed)
	tokens := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		tok := Normalize(part)
		if tok == "" {
			continue
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		tokens = append(tokens, tok)
	}
	return Query{
		Raw:        trimmed,
		Normalized: Normalize(trimmed),
		Tokens:     tokens,
	}
}

func splitQueryTerms(s string) []string {
	var terms []string
	var cur strings.Builder
	runes := []rune(s)

	flush := func() {
		if cur.Len() > 0 {
			terms = append(terms, cur.String())
			cur.Reset()
		}
	}

	for i := 0; i < len(runes); {
		r := runes[i]
		if unicode.IsSpace(r) {
			flush()
			i++
			continue
		}
		if r == '"' && cur.Len() == 0 {
			closeIdx := -1
			hasSpace := false
			for j := i + 1; j < len(runes); j++ {
				if runes[j] == '"' {
					closeIdx = j
					break
				}
				if unicode.IsSpace(runes[j]) {
					hasSpace = true
				}
			}
			if closeIdx > i+1 && hasSpace {
				terms = append(terms, string(runes[i+1:closeIdx]))
				i = closeIdx + 1
				continue
			}
		}
		cur.WriteRune(r)
		i++
	}
	flush()
	return terms
}

func Normalize(text string) string {
	folded, _ := normalizeRunes([]rune(text), false, false)
	return folded
}

func NormalizeWithMap(text string) (string, []int) {
	return normalizeRunes([]rune(text), false, true)
}

func NormalizeMarkdown(text string) string {
	folded, _ := normalizeRunes([]rune(text), true, false)
	return folded
}

func NormalizeMarkdownWithMap(text string) (string, []int) {
	return normalizeRunes([]rune(text), true, true)
}

func normalizeRunes(runes []rune, decodeMarkdown bool, trackMap bool) (string, []int) {
	if len(runes) == 0 {
		return "", nil
	}

	var decoded []rune
	var decodedIdx []int
	if decodeMarkdown {
		decoded, decodedIdx = decodeMarkdownRunes(runes, 0, len(runes), trackMap)
	} else {
		decoded = runes
	}

	var b strings.Builder
	b.Grow(len(decoded))
	var origMap []int
	if trackMap {
		origMap = make([]int, 0, len(decoded))
	}

	emit := func(r rune, origPos int) {
		b.WriteRune(r)
		if trackMap {
			origMap = append(origMap, origPos)
		}
	}

	for i, r := range decoded {
		origPos := i
		if decodeMarkdown && trackMap {
			origPos = decodedIdx[i]
		}
		foldRune(r, origPos, emit)
	}

	return b.String(), origMap
}

func decodeMarkdownRunes(runes []rune, start, end int, trackMap bool) ([]rune, []int) {
	out := make([]rune, 0, end-start)
	var idx []int
	if trackMap {
		idx = make([]int, 0, end-start)
	}

	for i := start; i < end; {
		r := runes[i]
		if r == '\\' && i+1 < end && isASCIIPunctuation(runes[i+1]) {
			out = append(out, runes[i+1])
			if trackMap {
				idx = append(idx, i+1)
			}
			i += 2
			continue
		}
		if r == '!' && i+1 < end && runes[i+1] == '[' {
			if labelStart, labelEnd, nextIdx, ok := parseMarkdownLink(runes, i+1, end); ok {
				sub, subIdx := decodeMarkdownRunes(runes, labelStart, labelEnd, trackMap)
				out = append(out, sub...)
				if trackMap {
					idx = append(idx, subIdx...)
				}
				i = nextIdx
				continue
			}
		}
		if r == '[' {
			if labelStart, labelEnd, nextIdx, ok := parseMarkdownLink(runes, i, end); ok {
				sub, subIdx := decodeMarkdownRunes(runes, labelStart, labelEnd, trackMap)
				out = append(out, sub...)
				if trackMap {
					idx = append(idx, subIdx...)
				}
				i = nextIdx
				continue
			}
		}
		out = append(out, r)
		if trackMap {
			idx = append(idx, i)
		}
		i++
	}
	return out, idx
}

func parseMarkdownLink(runes []rune, openBracket, end int) (labelStart, labelEnd, nextIdx int, ok bool) {
	depth := 0
	closeBracket := -1
	for i := openBracket; i < end; i++ {
		if runes[i] == '\\' && i+1 < end {
			i++
			continue
		}
		if runes[i] == '\n' && i+1 < end && runes[i+1] == '\n' {
			return 0, 0, 0, false
		}
		switch runes[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				closeBracket = i
			}
		}
		if closeBracket >= 0 {
			break
		}
	}
	if closeBracket < 0 || closeBracket+1 >= end || runes[closeBracket+1] != '(' {
		return 0, 0, 0, false
	}

	parenDepth := 0
	closeParen := -1
	for i := closeBracket + 1; i < end; i++ {
		if runes[i] == '\\' && i+1 < end {
			i++
			continue
		}
		if runes[i] == '\n' {
			return 0, 0, 0, false
		}
		switch runes[i] {
		case '(':
			parenDepth++
		case ')':
			parenDepth--
			if parenDepth == 0 {
				closeParen = i
			}
		}
		if closeParen >= 0 {
			break
		}
	}
	if closeParen < 0 {
		return 0, 0, 0, false
	}
	return openBracket + 1, closeBracket, closeParen + 1, true
}

func isASCIIPunctuation(r rune) bool {
	return (r >= '!' && r <= '/') ||
		(r >= ':' && r <= '@') ||
		(r >= '[' && r <= '`') ||
		(r >= '{' && r <= '~')
}

func foldRune(r rune, origPos int, emit func(rune, int)) {
	if r < utf8.RuneSelf {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		emit(r, origPos)
		return
	}

	switch r {
	case '\u2018', '\u2019', '\u201A', '\u201B', '\u02BC', '\u2032', '\uFF07':
		emit('\'', origPos)
		return
	case '\u201C', '\u201D', '\u201E', '\u201F', '\uFF02':
		emit('"', origPos)
		return
	case '\u2010', '\u2011', '\u2012', '\u2013', '\u2014', '\u2212':
		emit('-', origPos)
		return
	case '\u0141', '\u0142':
		emit('l', origPos)
		return
	case '\u00D8', '\u00F8':
		emit('o', origPos)
		return
	case '\u0110', '\u0111', '\u00D0', '\u00F0':
		emit('d', origPos)
		return
	case '\u0126', '\u0127':
		emit('h', origPos)
		return
	case '\u0166', '\u0167':
		emit('t', origPos)
		return
	case '\u0131':
		emit('i', origPos)
		return
	case '\u00DF', '\u1E9E':
		emit('s', origPos)
		emit('s', origPos)
		return
	case '\u00C6', '\u00E6':
		emit('a', origPos)
		emit('e', origPos)
		return
	case '\u0152', '\u0153':
		emit('o', origPos)
		emit('e', origPos)
		return
	case '\u00DE', '\u00FE':
		emit('t', origPos)
		emit('h', origPos)
		return
	}

	if preserveComposedCJK(r) {
		emit(unicode.ToLower(r), origPos)
		return
	}

	decomposed := norm.NFKD.String(string(r))
	for _, dr := range decomposed {
		if unicode.Is(unicode.Mn, dr) {
			continue
		}
		emit(unicode.ToLower(dr), origPos)
	}
}

func preserveComposedCJK(r rune) bool {
	return (r >= 0x3040 && r <= 0x30FF) ||
		(r >= 0xAC00 && r <= 0xD7A3) ||
		(r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0x20000 && r <= 0x323AF)
}

func IsCJKRune(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0x20000 && r <= 0x323AF) ||
		(r >= 0x3040 && r <= 0x309F) ||
		(r >= 0x30A0 && r <= 0x30FF) ||
		(r >= 0x31F0 && r <= 0x31FF) ||
		(r >= 0xAC00 && r <= 0xD7A3) ||
		(r >= 0x1100 && r <= 0x11FF) ||
		(r >= 0x3130 && r <= 0x318F)
}

func CJKBigramsSlice(normalized string) []string {
	var pairs []string
	var seen map[string]struct{}
	var prev rune
	prevCJK := false

	for _, r := range normalized {
		if !IsCJKRune(r) {
			prevCJK = false
			continue
		}
		if prevCJK {
			pair := string([]rune{prev, r})
			if seen == nil {
				seen = make(map[string]struct{}, 8)
			}
			if _, dup := seen[pair]; !dup {
				seen[pair] = struct{}{}
				pairs = append(pairs, pair)
			}
		}
		prev = r
		prevCJK = true
	}
	return pairs
}

func CJKBigrams(normalized string) string {
	pairs := CJKBigramsSlice(normalized)
	if len(pairs) == 0 {
		return ""
	}
	return strings.Join(pairs, " ")
}

func FindMatchRange(original string, markdown bool, q Query) (runeStart, runeLen int, ok bool) {
	var normalized string
	var origMap []int
	if markdown {
		normalized, origMap = NormalizeMarkdownWithMap(original)
	} else {
		normalized, origMap = NormalizeWithMap(original)
	}
	if len(origMap) == 0 {
		return 0, 0, false
	}

	matchBytePos := -1
	matchRuneLen := 0
	if q.Normalized != "" {
		if pos := strings.Index(normalized, q.Normalized); pos >= 0 {
			matchBytePos = pos
			matchRuneLen = utf8.RuneCountInString(q.Normalized)
		}
	}
	if matchBytePos < 0 {
		for _, tok := range q.Tokens {
			if tok == "" {
				continue
			}
			if pos := strings.Index(normalized, tok); pos >= 0 {
				if matchBytePos < 0 || pos < matchBytePos {
					matchBytePos = pos
					matchRuneLen = utf8.RuneCountInString(tok)
				}
			}
		}
	}
	if matchBytePos < 0 {
		return 0, 0, false
	}

	normStart := utf8.RuneCountInString(normalized[:matchBytePos])
	if normStart < 0 || normStart >= len(origMap) {
		return 0, 0, false
	}
	normEnd := min(normStart+max(1, matchRuneLen), len(origMap))
	origStart := origMap[normStart]
	origEnd := origMap[normEnd-1] + 1
	return origStart, max(1, origEnd-origStart), true
}

const (
	QualityExact        = 40
	QualityPrefix       = 30
	QualityWordBoundary = 20
	QualitySubstring    = 10
)

func ScoreField(normalizedField, token string) (int, bool) {
	if normalizedField == "" || token == "" {
		return 0, false
	}
	if normalizedField == token {
		return QualityExact, true
	}
	if strings.HasPrefix(normalizedField, token) {
		return QualityPrefix, true
	}
	idx := strings.Index(normalizedField, token)
	if idx < 0 {
		return 0, false
	}
	best := QualitySubstring
	offset := 0
	for {
		pos := strings.Index(normalizedField[offset:], token)
		if pos < 0 {
			break
		}
		absPos := offset + pos
		if absPos == 0 {
			return QualityPrefix, true
		}
		prev, _ := utf8.DecodeLastRuneInString(normalizedField[:absPos])
		if isWordSeparator(prev) {
			best = QualityWordBoundary
			break
		}
		offset = absPos + len(token)
		if offset >= len(normalizedField) {
			break
		}
	}
	return best, true
}

func isWordSeparator(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)
}
