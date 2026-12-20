package pinyin

import (
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	gopinyin "github.com/mozillazg/go-pinyin"
	"golang.org/x/text/unicode/norm"
)

const (
	maxReadingsPerRune = 4
	maxAltCombos       = 4

	scoreExactLower  = 2000
	scorePrefixLower = 1500
	scoreExactFull   = 1380
	scoreExactAbbr   = 1300
	scorePrefixAbbr  = 1180
	scoreSubstrLower = 1050
	scorePrefixFull  = 950
	scoreSubstrFull  = 840

	fuzzyBaseScore = 520
	fuzzyMaxScore  = 750 // Hard-capped <= 760 and strictly below min(scoreSubstrFull) == 760.
)

// Tokens holds precomputed lowercase text, primary/alternate pinyin forms, and a 64-bit character bitmask.
type Tokens struct {
	Lower    string
	Full     string
	Abbr     string
	AltFulls []string
	AltAbbrs []string
	Mask     uint64
}

// Query holds a pre-normalized search query for zero-allocation matching inside hot loops.
type Query struct {
	Norm    string
	Compact string
	Mask    uint64
	IsASCII bool
}

type bmpSlot struct {
	offset   uint32
	count    uint8
	priority bool
}

var (
	bmpOnce  sync.Once
	bmpTable [65536]bmpSlot
	bmpArena []string
)

// High-frequency modern Chinese polyphones prioritized during bounded combination expansion
// so obscure archaic Unihan readings in long phrases do not crowd out everyday pronunciations.
var priorityPolyphones = [...]rune{
	'重', '乐', '行', '长', '调', '厦', '藏', '单', '朝', '传',
	'弹', '校', '还', '会', '角', '解', '觉', '率', '秘', '模',
	'强', '塞', '省', '宿', '削', '血', '咽', '殷', '择', '曾',
	'扎', '折', '着', '属', '数', '说', '拓', '系', '纤', '降',
	'卡', '壳', '绿', '略', '女', '虐', '没', '朴', '瀑', '曝',
	'栖', '茜', '翘', '雀', '杉', '召', '什', '乘', '盛', '识',
	'似', '熟', '汤', '褪', '恶', '吓', '巷', '臭', '钥', '尉',
	'蔚', '员', '攒', '轧', '粘', '爪', '椎', '伺', '参', '差',
	'称', '畜', '都', '度', '囤', '番', '佛', '否', '龟', '和',
	'核', '奇', '茄', '劲', '烙', '勒', '俩', '了', '露', '陆',
	'落', '脉', '埋', '蔓', '泌', '抹', '缪', '拗', '娜', '迫',
	'胖', '刨', '炮', '薄', '柏', '便', '辟', '屏', '泊', '脯',
}

func ensureBMP() {
	bmpOnce.Do(initBMP)
}

func initBMP() {
	var prioritySet [65536]bool
	for _, r := range priorityPolyphones {
		if r >= 0 && r <= 0xFFFF {
			prioritySet[r] = true
		}
	}

	intern := make(map[string]string, 512)
	arena := make([]string, 0, 32768)
	var localBuf [maxReadingsPerRune]string

	for code, raw := range gopinyin.PinyinDict {
		if code < 0 || code > 0xFFFF || raw == "" {
			continue
		}
		n := extractCleanReadings(raw, &localBuf)
		if n == 0 {
			continue
		}
		offset := uint32(len(arena))
		for i := 0; i < n; i++ {
			s := localBuf[i]
			if canonical, ok := intern[s]; ok {
				s = canonical
			} else {
				intern[s] = s
			}
			arena = append(arena, s)
		}
		bmpTable[code] = bmpSlot{
			offset:   offset,
			count:    uint8(n),
			priority: prioritySet[code],
		}
	}
	bmpArena = arena
}

// extractCleanReadings parses comma-separated dictionary syllables into up to maxReadingsPerRune
// deduplicated, pure lowercase ASCII [a-z]+ syllables. Syllables containing 'v' (from ü) also
// include their 'u' input-method variant if space permits.
func extractCleanReadings(raw string, out *[maxReadingsPerRune]string) int {
	n := 0
	rem := raw
	for rem != "" && n < maxReadingsPerRune {
		var part string
		if idx := strings.IndexByte(rem, ','); idx >= 0 {
			part = rem[:idx]
			rem = rem[idx+1:]
		} else {
			part = rem
			rem = ""
		}
		syl := cleanSyllable(part)
		if syl == "" {
			continue
		}
		if !containsStr(out[:n], syl) {
			out[n] = syl
			n++
		}
	}
	// Append u-variant for v-syllables (e.g. "lve" -> "lue", "nv" -> "nu") if room remains.
	baseCount := n
	for i := 0; i < baseCount && n < maxReadingsPerRune; i++ {
		if strings.IndexByte(out[i], 'v') >= 0 {
			uVar := strings.ReplaceAll(out[i], "v", "u")
			if !containsStr(out[:n], uVar) {
				out[n] = uVar
				n++
			}
		}
	}
	return n
}

func containsStr(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

// cleanSyllable strips tone marks, combining diacritics, and non-ASCII runes,
// guaranteeing a 100% pure lowercase ASCII [a-z]+ output (or "" if no letters remain).
func cleanSyllable(raw string) string {
	var buf [24]byte
	n := 0
	for _, r := range raw {
		b := foldToLowerASCIIAlpha(r)
		if b == 0 {
			continue
		}
		if n < len(buf) {
			buf[n] = b
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return string(buf[:n])
}

func foldToLowerASCIIAlpha(r rune) byte {
	if r >= 'a' && r <= 'z' {
		return byte(r)
	}
	if r >= 'A' && r <= 'Z' {
		return byte(r + ('a' - 'A'))
	}
	switch r {
	case 'ā', 'á', 'ǎ', 'à', 'Ā', 'Á', 'Ǎ', 'À', 'ä', 'â', 'ã', 'å', 'Ä', 'Â', 'Ã', 'Å':
		return 'a'
	case 'ē', 'é', 'ě', 'è', 'ê', 'ế', 'ề', 'Ē', 'É', 'Ě', 'È', 'Ê', 'Ế', 'Ề', 'ë', 'Ë':
		return 'e'
	case 'ī', 'í', 'ǐ', 'ì', 'Ī', 'Í', 'Ǐ', 'Ì', 'ï', 'î', 'Ï', 'Î':
		return 'i'
	case 'ō', 'ó', 'ǒ', 'ò', 'Ō', 'Ó', 'Ǒ', 'Ò', 'ö', 'ô', 'õ', 'Ö', 'Ô', 'Õ':
		return 'o'
	case 'ū', 'ú', 'ǔ', 'ù', 'Ū', 'Ú', 'Ǔ', 'Ù', 'û', 'Û':
		return 'u'
	case 'ü', 'ǖ', 'ǘ', 'ǚ', 'ǜ', 'Ü', 'Ǖ', 'Ǘ', 'Ǚ', 'Ǜ':
		return 'v'
	case 'ń', 'ň', 'ǹ', 'Ń', 'Ň', 'Ǹ', 'ñ', 'Ñ':
		return 'n'
	case 'ḿ', 'Ḿ':
		return 'm'
	case 'ç', 'Ç':
		return 'c'
	}
	return 0
}

func startsFoldableLatin(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	if r <= 0xFFFF && bmpTable[r].count > 0 {
		return false
	}
	b, _ := foldLatinKeepCase(r)
	return b != 0
}

func foldLatinKeepCase(r rune) (lower byte, isUpper bool) {
	if r <= 0xFFFF && bmpTable[r].count > 0 {
		return 0, false
	}
	b := foldToLowerASCIIAlpha(r)
	if b == 0 {
		return 0, false
	}
	return b, unicode.IsUpper(r)
}

func lookupNonBMPSyllables(r rune, out *[maxReadingsPerRune]string) int {
	args := gopinyin.Args{
		Style:     gopinyin.Normal,
		Heteronym: true,
		Fallback: func(rune, gopinyin.Args) []string {
			return nil
		},
	}
	rawList := gopinyin.SinglePinyin(r, args)
	n := 0
	for _, item := range rawList {
		if n >= maxReadingsPerRune {
			break
		}
		syl := cleanSyllable(item)
		if syl != "" && !containsStr(out[:n], syl) {
			out[n] = syl
			n++
		}
	}
	baseCount := n
	for i := 0; i < baseCount && n < maxReadingsPerRune; i++ {
		if strings.IndexByte(out[i], 'v') >= 0 {
			uVar := strings.ReplaceAll(out[i], "v", "u")
			if !containsStr(out[:n], uVar) {
				out[n] = uVar
				n++
			}
		}
	}
	return n
}

// Normalize validates UTF-8 (skipping invalid bytes) and converts decomposed Unicode
// (such as macOS APFS NFD strings) into NFC, taking a zero-allocation fast path for
// pure ASCII and standard BMP CJK Unified Ideographs.
func Normalize(s string) string {
	if s == "" {
		return ""
	}
	pureASCII := true
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			pureASCII = false
			break
		}
	}
	if pureASCII {
		return s
	}

	validUTF8 := true
	mayNeedNFC := false
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && width == 1 {
			validUTF8 = false
			i++
			continue
		}
		i += width
		if !isNFCInertCJK(r) {
			mayNeedNFC = true
		}
	}

	clean := s
	if !validUTF8 {
		var sb strings.Builder
		sb.Grow(len(s))
		for i := 0; i < len(s); {
			r, width := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && width == 1 {
				i++
				continue
			}
			sb.WriteString(s[i : i+width])
			i += width
		}
		clean = sb.String()
	}

	if mayNeedNFC && !norm.NFC.IsNormalString(clean) {
		clean = norm.NFC.String(clean)
	}
	return clean
}

func isNFCInertCJK(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3400 && r <= 0x4DBF)
}

func toLowerNormalized(normStr string) string {
	if normStr == "" {
		return ""
	}
	pureASCII := true
	hasUpperASCII := false
	for i := 0; i < len(normStr); i++ {
		b := normStr[i]
		if b >= utf8.RuneSelf {
			pureASCII = false
			break
		}
		if b >= 'A' && b <= 'Z' {
			hasUpperASCII = true
		}
	}
	if pureASCII {
		if !hasUpperASCII {
			return normStr
		}
		buf := make([]byte, len(normStr))
		for i := 0; i < len(normStr); i++ {
			b := normStr[i]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			buf[i] = b
		}
		return string(buf)
	}

	needsLower := false
	for _, r := range normStr {
		if (r >= 'A' && r <= 'Z') || (r >= utf8.RuneSelf && unicode.ToLower(r) != r) {
			needsLower = true
			break
		}
	}
	if !needsLower {
		return normStr
	}
	return strings.ToLower(normStr)
}

// CharMask computes a 64-bit character presence bitmask with zero heap allocations.
// Bits 0..25 encode ASCII 'a'..'z' (case-folded), bits 26..35 encode '0'..'9',
// and bits 36..63 encode hash buckets for non-ASCII, non-space Unicode runes.
func CharMask(s string) uint64 {
	var mask uint64
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 'a' && b <= 'z' {
				mask |= uint64(1) << (b - 'a')
			} else if b >= 'A' && b <= 'Z' {
				mask |= uint64(1) << (b - 'A')
			} else if b >= '0' && b <= '9' {
				mask |= uint64(1) << (26 + (b - '0'))
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(s[i:])
		i += width
		if r == utf8.RuneError && width == 1 {
			continue
		}
		if unicode.IsSpace(r) {
			continue
		}
		rl := unicode.ToLower(r)
		h := (uint64(rl) * 2654435761) >> 16
		mask |= uint64(1) << (36 + (h % 28))
	}
	return mask
}

type tokenSeg struct {
	readings [maxReadingsPerRune]string
	count    uint8
	priority bool
}

// Build constructs precomputed pinyin Tokens and a 64-bit character bitmask for text.
func Build(text string) Tokens {
	ensureBMP()

	clean := Normalize(text)
	if clean == "" {
		return Tokens{}
	}
	lower := toLowerNormalized(clean)

	var stackSegs [32]tokenSeg
	segs := stackSegs[:0]
	hasPoly := false

	for i := 0; i < len(clean); {
		b := clean[i]
		if b < utf8.RuneSelf {
			if isASCIIAlpha(b) {
				start := i
				i++
				for i < len(clean) && clean[i] < utf8.RuneSelf && isASCIIAlpha(clean[i]) {
					i++
				}
				// If immediately followed by non-CJK accented Latin letters (e.g. "Café", "Résumé"),
				// fold the contiguous Latin word together instead of splitting its initial.
				if i < len(clean) && clean[i] >= utf8.RuneSelf && startsFoldableLatin(clean[i:]) {
					var wordBuf [64]byte
					wordBytes := append(wordBuf[:0], clean[start:i]...)
					for i < len(clean) {
						if clean[i] < utf8.RuneSelf {
							if isASCIIAlpha(clean[i]) {
								wordBytes = append(wordBytes, clean[i])
								i++
								continue
							}
							break
						}
						r, w := utf8.DecodeRuneInString(clean[i:])
						if folded, isUpper := foldLatinKeepCase(r); folded != 0 {
							if isUpper {
								wordBytes = append(wordBytes, folded-('a'-'A'))
							} else {
								wordBytes = append(wordBytes, folded)
							}
							i += w
							continue
						}
						break
					}
					segs = appendASCIIAlphaWord(segs, string(wordBytes))
					continue
				}
				segs = appendASCIIAlphaWord(segs, clean[start:i])
				continue
			}
			if b >= '0' && b <= '9' {
				start := i
				i++
				for i < len(clean) && clean[i] >= '0' && clean[i] <= '9' {
					i++
				}
				numStr := clean[start:i]
				var seg tokenSeg
				seg.readings[0] = numStr
				seg.count = 1
				segs = append(segs, seg)
				continue
			}
			i++
			continue
		}

		r, width := utf8.DecodeRuneInString(clean[i:])
		if r <= 0xFFFF && bmpTable[r].count > 0 {
			i += width
			slot := bmpTable[r]
			var seg tokenSeg
			for k := uint8(0); k < slot.count; k++ {
				seg.readings[k] = bmpArena[slot.offset+uint32(k)]
			}
			seg.count = slot.count
			seg.priority = slot.priority
			if slot.count > 1 {
				hasPoly = true
			}
			segs = append(segs, seg)
			continue
		}
		if folded, isUpper := foldLatinKeepCase(r); folded != 0 {
			var wordBuf [64]byte
			wordBytes := wordBuf[:0]
			if isUpper {
				wordBytes = append(wordBytes, folded-('a'-'A'))
			} else {
				wordBytes = append(wordBytes, folded)
			}
			i += width
			for i < len(clean) {
				if clean[i] < utf8.RuneSelf {
					if isASCIIAlpha(clean[i]) {
						wordBytes = append(wordBytes, clean[i])
						i++
						continue
					}
					break
				}
				nr, nw := utf8.DecodeRuneInString(clean[i:])
				if nf, nu := foldLatinKeepCase(nr); nf != 0 {
					if nu {
						wordBytes = append(wordBytes, nf-('a'-'A'))
					} else {
						wordBytes = append(wordBytes, nf)
					}
					i += nw
					continue
				}
				break
			}
			segs = appendASCIIAlphaWord(segs, string(wordBytes))
			continue
		}
		i += width
		if r <= 0xFFFF {
			continue
		}

		var nonBMP [maxReadingsPerRune]string
		cnt := lookupNonBMPSyllables(r, &nonBMP)
		if cnt > 0 {
			var seg tokenSeg
			seg.readings = nonBMP
			seg.count = uint8(cnt)
			if cnt > 1 {
				hasPoly = true
			}
			segs = append(segs, seg)
		}
	}

	if len(segs) == 0 {
		return Tokens{
			Lower: lower,
			Mask:  CharMask(lower),
		}
	}

	fullLen := 0
	for idx := range segs {
		fullLen += len(segs[idx].readings[0])
	}
	var fullBuilder strings.Builder
	fullBuilder.Grow(fullLen)
	abbrBuf := make([]byte, len(segs))
	for idx := range segs {
		p := segs[idx].readings[0]
		fullBuilder.WriteString(p)
		abbrBuf[idx] = p[0]
	}
	full := fullBuilder.String()
	abbr := string(abbrBuf)

	mask := CharMask(lower) | CharMask(full) | CharMask(abbr)

	if !hasPoly {
		return Tokens{
			Lower: lower,
			Full:  full,
			Abbr:  abbr,
			Mask:  mask,
		}
	}

	altFulls, altAbbrs := expandPolyphones(segs, full, abbr)
	for _, af := range altFulls {
		mask |= CharMask(af)
	}
	for _, aa := range altAbbrs {
		mask |= CharMask(aa)
	}

	return Tokens{
		Lower:    lower,
		Full:     full,
		Abbr:     abbr,
		AltFulls: altFulls,
		AltAbbrs: altAbbrs,
		Mask:     mask,
	}
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIIUpper(b byte) bool {
	return b >= 'A' && b <= 'Z'
}

func isASCIILower(b byte) bool {
	return b >= 'a' && b <= 'z'
}

// appendASCIIAlphaWord splits CamelCase / short acronym boundaries (e.g. "WeChat" -> "we","chat";
// "VSCode" -> "v","s","code"; "QQ" -> "q","q"; "README" -> "readme") into lowercase ASCII segments.
func appendASCIIAlphaWord(segs []tokenSeg, word string) []tokenSeg {
	if len(word) == 0 {
		return segs
	}
	allUpperLen := 0
	for allUpperLen < len(word) && isASCIIUpper(word[allUpperLen]) {
		allUpperLen++
	}
	if allUpperLen == len(word) && len(word) <= 3 {
		for i := 0; i < len(word); i++ {
			var seg tokenSeg
			seg.readings[0] = asciiLowerSingle(word[i])
			seg.count = 1
			segs = append(segs, seg)
		}
		return segs
	}

	segStart := 0
	for i := 1; i < len(word); i++ {
		split := false
		if isASCIIUpper(word[i]) {
			if isASCIILower(word[i-1]) {
				split = true
			} else if i+1 < len(word) && isASCIILower(word[i+1]) {
				split = true
			} else if i-segStart < 3 && allUpperPrefixBeforeLower(word) <= 3 {
				split = true
			}
		}
		if split {
			segs = appendLowerASCIISlice(segs, word[segStart:i])
			segStart = i
		}
	}
	segs = appendLowerASCIISlice(segs, word[segStart:])
	return segs
}

func allUpperPrefixBeforeLower(word string) int {
	n := 0
	for n < len(word) && isASCIIUpper(word[n]) {
		n++
	}
	// In "VSCode", n == 3 ('V','S','C'), so acronym before "Code" has length 2.
	if n < len(word) && n > 1 {
		return n - 1
	}
	return n
}

var singleLowerTable = [26]string{
	"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m",
	"n", "o", "p", "q", "r", "s", "t", "u", "v", "w", "x", "y", "z",
}

func asciiLowerSingle(b byte) string {
	if b >= 'A' && b <= 'Z' {
		return singleLowerTable[b-'A']
	}
	return singleLowerTable[b-'a']
}

func appendLowerASCIISlice(segs []tokenSeg, part string) []tokenSeg {
	if len(part) == 1 {
		var seg tokenSeg
		seg.readings[0] = asciiLowerSingle(part[0])
		seg.count = 1
		return append(segs, seg)
	}
	hasUpper := false
	for i := 0; i < len(part); i++ {
		if isASCIIUpper(part[i]) {
			hasUpper = true
			break
		}
	}
	lowerPart := part
	if hasUpper {
		buf := make([]byte, len(part))
		for i := 0; i < len(part); i++ {
			b := part[i]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			buf[i] = b
		}
		lowerPart = string(buf)
	}
	var seg tokenSeg
	seg.readings[0] = lowerPart
	seg.count = 1
	return append(segs, seg)
}

func expandPolyphones(segs []tokenSeg, primaryFull, primaryAbbr string) ([]string, []string) {
	var priorityIdxs [16]int
	var otherIdxs [16]int
	pCount, oCount := 0, 0
	for i := range segs {
		if segs[i].count <= 1 {
			continue
		}
		if segs[i].priority {
			if pCount < len(priorityIdxs) {
				priorityIdxs[pCount] = i
				pCount++
			}
		} else {
			if oCount < len(otherIdxs) {
				otherIdxs[oCount] = i
				oCount++
			}
		}
	}

	var polyIdxs [32]int
	polyCount := 0
	for i := 0; i < pCount; i++ {
		polyIdxs[polyCount] = priorityIdxs[i]
		polyCount++
	}
	for i := 0; i < oCount; i++ {
		polyIdxs[polyCount] = otherIdxs[i]
		polyCount++
	}
	if polyCount == 0 {
		return nil, nil
	}

	const maxTotal = 1 + maxAltCombos
	choices := make([][]uint8, 1, maxTotal)
	choices[0] = make([]uint8, len(segs))

	// Pass 1: expand second reading across polyphone positions in priority order.
	for p := 0; p < polyCount && len(choices) < maxTotal; p++ {
		segIdx := polyIdxs[p]
		curLen := len(choices)
		for c := 0; c < curLen && len(choices) < maxTotal; c++ {
			next := make([]uint8, len(segs))
			copy(next, choices[c])
			next[segIdx] = 1
			choices = append(choices, next)
		}
	}

	// Pass 2: fill any remaining slots with 3rd/4th readings (e.g. single-polyphone words).
	for p := 0; p < polyCount && len(choices) < maxTotal; p++ {
		segIdx := polyIdxs[p]
		for rIdx := uint8(2); rIdx < segs[segIdx].count && len(choices) < maxTotal; rIdx++ {
			curLen := len(choices)
			for c := 0; c < curLen && len(choices) < maxTotal; c++ {
				if choices[c][segIdx] != 0 {
					continue
				}
				next := make([]uint8, len(segs))
				copy(next, choices[c])
				next[segIdx] = rIdx
				choices = append(choices, next)
			}
		}
	}

	altFulls := make([]string, 0, len(choices)-1)
	altAbbrs := make([]string, 0, len(choices)-1)
	abbrBuf := make([]byte, len(segs))

	for c := 1; c < len(choices); c++ {
		choice := choices[c]
		fullLen := 0
		for i := range segs {
			r := segs[i].readings[choice[i]]
			fullLen += len(r)
			abbrBuf[i] = r[0]
		}
		var sb strings.Builder
		sb.Grow(fullLen)
		for i := range segs {
			sb.WriteString(segs[i].readings[choice[i]])
		}
		af := sb.String()
		if af != primaryFull && !containsStr(altFulls, af) && len(altFulls) < maxAltCombos {
			altFulls = append(altFulls, af)
		}
		aa := string(abbrBuf)
		if aa != primaryAbbr && !containsStr(altAbbrs, aa) && len(altAbbrs) < maxAltCombos {
			altAbbrs = append(altAbbrs, aa)
		}
	}

	if len(altFulls) == 0 {
		altFulls = nil
	}
	if len(altAbbrs) == 0 {
		altAbbrs = nil
	}
	return altFulls, altAbbrs
}

// PrepareQuery normalizes raw search text outside the candidate loop so MatchTokens runs with 0 allocations.
func PrepareQuery(raw string) Query {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return Query{IsASCII: true}
	}
	normStr := toLowerNormalized(strings.TrimSpace(Normalize(trimmed)))
	if normStr == "" {
		return Query{IsASCII: true}
	}

	isASCII := true
	hasSpace := false
	allNonSpaceASCII := true
	for i := 0; i < len(normStr); {
		b := normStr[i]
		if b < utf8.RuneSelf {
			if b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f' {
				hasSpace = true
			}
			i++
			continue
		}
		isASCII = false
		r, width := utf8.DecodeRuneInString(normStr[i:])
		i += width
		if unicode.IsSpace(r) {
			hasSpace = true
		} else {
			allNonSpaceASCII = false
		}
	}

	var compact string
	if isASCII {
		if !hasSpace {
			compact = normStr
		} else {
			buf := make([]byte, 0, len(normStr))
			for i := 0; i < len(normStr); i++ {
				b := normStr[i]
				if b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f' {
					continue
				}
				buf = append(buf, b)
			}
			compact = string(buf)
		}
	} else if allNonSpaceASCII && hasSpace {
		// Handles Unicode space separators (e.g. macOS IME U+2006 Six-Per-Em Space) between ASCII pinyin syllables.
		buf := make([]byte, 0, len(normStr))
		for i := 0; i < len(normStr); {
			b := normStr[i]
			if b < utf8.RuneSelf {
				if b != ' ' && b != '\t' && b != '\n' && b != '\r' && b != '\v' && b != '\f' {
					buf = append(buf, b)
				}
				i++
				continue
			}
			_, width := utf8.DecodeRuneInString(normStr[i:])
			i += width
		}
		compact = string(buf)
		isASCII = true
	}

	return Query{
		Norm:    normStr,
		Compact: compact,
		Mask:    CharMask(normStr),
		IsASCII: isASCII,
	}
}

// MatchScore is a convenience wrapper returning the match score (0 if unmatched).
func MatchScore(query, target string) int {
	q := PrepareQuery(query)
	if q.Norm == "" {
		return 0
	}
	score, ok := MatchTokens(q, Build(target))
	if !ok {
		return 0
	}
	return score
}

// MatchTokens evaluates q against tok with zero heap allocations and a strictly stratified scoring ladder.
func MatchTokens(q Query, tok Tokens) (int, bool) {
	if q.Mask&^tok.Mask != 0 {
		return 0, false
	}
	return matchTokensSlow(&q, &tok)
}

func matchTokensSlow(q *Query, tok *Tokens) (int, bool) {
	if q.Norm == "" || tok.Lower == "" {
		return 0, false
	}

	// 1. Exact normalized text match: 2000
	if tok.Lower == q.Norm {
		return scoreExactLower, true
	}

	// 2. Exact normalized text prefix: 1500 - min(lenDiff, 120)
	if strings.HasPrefix(tok.Lower, q.Norm) {
		lenDiff := len(tok.Lower) - len(q.Norm)
		return scorePrefixLower - minInt(lenDiff, 120), true
	}

	// 3. Exact full pinyin match (primary or polyphone alternates): 1380
	if q.Compact != "" {
		if tok.Full == q.Compact {
			return scoreExactFull, true
		}
		for _, af := range tok.AltFulls {
			if af == q.Compact {
				return scoreExactFull, true
			}
		}

		// 4. Exact initials match (primary or polyphone alternates): 1300
		if tok.Abbr == q.Compact {
			return scoreExactAbbr, true
		}
		for _, aa := range tok.AltAbbrs {
			if aa == q.Compact {
				return scoreExactAbbr, true
			}
		}

		// 5. Initials prefix match: 1180 - min(lenDiff*2, 100)
		bestAbbrDiff := -1
		if strings.HasPrefix(tok.Abbr, q.Compact) {
			bestAbbrDiff = len(tok.Abbr) - len(q.Compact)
		}
		for _, aa := range tok.AltAbbrs {
			if strings.HasPrefix(aa, q.Compact) {
				d := len(aa) - len(q.Compact)
				if bestAbbrDiff < 0 || d < bestAbbrDiff {
					bestAbbrDiff = d
				}
			}
		}
		if bestAbbrDiff >= 0 {
			return scorePrefixAbbr - minInt(bestAbbrDiff*2, 100), true
		}
	}

	// 6. Exact normalized text substring: 1050 - min(idx*4, 120)
	if idx := strings.Index(tok.Lower, q.Norm); idx >= 0 {
		return scoreSubstrLower - minInt(idx*4, 120), true
	}

	if q.Compact != "" {
		// 7. Full pinyin prefix match: 950 - min(lenDiff, 100)
		bestFullDiff := -1
		if strings.HasPrefix(tok.Full, q.Compact) {
			bestFullDiff = len(tok.Full) - len(q.Compact)
		}
		for _, af := range tok.AltFulls {
			if strings.HasPrefix(af, q.Compact) {
				d := len(af) - len(q.Compact)
				if bestFullDiff < 0 || d < bestFullDiff {
					bestFullDiff = d
				}
			}
		}
		if bestFullDiff >= 0 {
			return scorePrefixFull - minInt(bestFullDiff, 100), true
		}

		// 8. Full pinyin substring match: 840 - min(idx*2, 80)
		bestFullIdx := -1
		if idx := strings.Index(tok.Full, q.Compact); idx >= 0 {
			bestFullIdx = idx
		}
		for _, af := range tok.AltFulls {
			if idx := strings.Index(af, q.Compact); idx >= 0 {
				if bestFullIdx < 0 || idx < bestFullIdx {
					bestFullIdx = idx
				}
			}
		}
		if bestFullIdx >= 0 {
			return scoreSubstrFull - minInt(bestFullIdx*2, 80), true
		}
	}

	// 9. Zero-allocation subsequence fuzzy match, hard-capped <= 750 (<= 760, strictly < 840-80=760).
	bestFuzzy := 0
	if q.IsASCII {
		if s, ok := fuzzySubseqASCII(q.Norm, tok.Lower, false); ok && s > bestFuzzy {
			bestFuzzy = s
		}
		if q.Compact != "" {
			if s, ok := fuzzySubseqASCII(q.Compact, tok.Abbr, true); ok && s > bestFuzzy {
				bestFuzzy = s
			}
			for _, aa := range tok.AltAbbrs {
				if s, ok := fuzzySubseqASCII(q.Compact, aa, true); ok && s > bestFuzzy {
					bestFuzzy = s
				}
			}
			if s, ok := fuzzySubseqASCII(q.Compact, tok.Full, false); ok && s > bestFuzzy {
				bestFuzzy = s
			}
			for _, af := range tok.AltFulls {
				if s, ok := fuzzySubseqASCII(q.Compact, af, false); ok && s > bestFuzzy {
					bestFuzzy = s
				}
			}
		}
	} else {
		if s, ok := fuzzySubseqRunes(q.Norm, tok.Lower); ok {
			bestFuzzy = s
		}
	}

	if bestFuzzy > 0 {
		if bestFuzzy > fuzzyMaxScore {
			bestFuzzy = fuzzyMaxScore
		}
		return bestFuzzy, true
	}
	return 0, false
}

// fuzzySubseqASCII performs a zero-allocation ASCII subsequence scan with linear streak bonus
// and hard ceiling fuzzyMaxScore (<= 760).
func fuzzySubseqASCII(pattern, target string, isAbbr bool) (int, bool) {
	pLen := len(pattern)
	tLen := len(target)
	if pLen == 0 || pLen > tLen {
		return 0, false
	}

	pIdx := 0
	firstIdx := -1
	prevIdx := -2
	consecutive := 0

	for tIdx := 0; tIdx < tLen && pIdx < pLen; tIdx++ {
		if target[tIdx] == pattern[pIdx] {
			if firstIdx < 0 {
				firstIdx = tIdx
			}
			if tIdx == prevIdx+1 {
				consecutive++
			}
			prevIdx = tIdx
			pIdx++
		}
	}
	if pIdx < pLen {
		return 0, false
	}

	span := prevIdx - firstIdx + 1
	score := fuzzyBaseScore + consecutive*12
	if firstIdx == 0 {
		score += 20
	} else if firstIdx < 8 {
		score += 16 - firstIdx*2
	}
	if span > 0 {
		score += (pLen * 40) / span
	}
	if isAbbr {
		score += 24
	}
	if score > fuzzyMaxScore {
		score = fuzzyMaxScore
	}
	return score, true
}

// fuzzySubseqRunes performs a zero-allocation Unicode rune subsequence scan on normalized text.
func fuzzySubseqRunes(pattern, target string) (int, bool) {
	if pattern == "" || len(pattern) > len(target) {
		return 0, false
	}

	tPos := 0
	runeIdx := 0
	firstIdx := -1
	prevIdx := -2
	matchedRunes := 0
	consecutive := 0

	for _, pr := range pattern {
		found := false
		for tPos < len(target) {
			tr, width := utf8.DecodeRuneInString(target[tPos:])
			tPos += width
			curIdx := runeIdx
			runeIdx++
			if tr == pr {
				if firstIdx < 0 {
					firstIdx = curIdx
				}
				if curIdx == prevIdx+1 {
					consecutive++
				}
				prevIdx = curIdx
				matchedRunes++
				found = true
				break
			}
		}
		if !found {
			return 0, false
		}
	}

	if matchedRunes == 0 {
		return 0, false
	}
	span := prevIdx - firstIdx + 1
	score := fuzzyBaseScore + consecutive*12
	if firstIdx == 0 {
		score += 20
	} else if firstIdx < 8 {
		score += 16 - firstIdx*2
	}
	if span > 0 {
		score += (matchedRunes * 40) / span
	}
	if score > fuzzyMaxScore {
		score = fuzzyMaxScore
	}
	return score, true
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
