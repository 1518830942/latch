package pinyin

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func isPureLowerASCIIAlnum(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')) {
			return false
		}
	}
	return true
}

func TestBMPSyllableTablePureASCII(t *testing.T) {
	ensureBMP()
	populated := 0
	for code := 0; code <= 0xFFFF; code++ {
		slot := bmpTable[code]
		if slot.count == 0 {
			continue
		}
		populated++
		if slot.count > maxReadingsPerRune {
			t.Fatalf("code U+%04X count %d exceeds max %d", code, slot.count, maxReadingsPerRune)
		}
		for k := uint8(0); k < slot.count; k++ {
			syl := bmpArena[slot.offset+uint32(k)]
			if syl == "" {
				t.Fatalf("code U+%04X has empty syllable", code)
			}
			if !utf8.ValidString(syl) {
				t.Fatalf("code U+%04X has invalid UTF-8 syllable %q", code, syl)
			}
			for i := 0; i < len(syl); i++ {
				if syl[i] < 'a' || syl[i] > 'z' {
					t.Fatalf("code U+%04X (%c) syllable %q contains non-[a-z] byte 0x%02X", code, rune(code), syl, syl[i])
				}
			}
		}
	}
	if populated < 20000 {
		t.Fatalf("expected >= 20000 populated BMP hanzi slots, got %d", populated)
	}

	// Specifically check tricky dictionary entries with ê, ế, ề, ü, ǖ, ǘ, ǚ, ǜ, ń, ň, ǹ, ḿ.
	tricky := []struct {
		text     string
		wantFull string
	}{
		{"欸", "ai"},
		{"战略", "zhanlve"},
		{"绿色", "lvse"},
		{"女性", "nvxing"},
		{"旅行", "lvxing"},
	}
	for _, tc := range tricky {
		tok := Build(tc.text)
		if tok.Full != tc.wantFull {
			t.Errorf("Build(%q).Full = %q, want %q", tc.text, tok.Full, tc.wantFull)
		}
		if !isPureLowerASCIIAlnum(tok.Full) || !isPureLowerASCIIAlnum(tok.Abbr) {
			t.Errorf("Build(%q) produced non-ASCII Full=%q Abbr=%q", tc.text, tok.Full, tok.Abbr)
		}
	}

	// Verify u-variant for ü ("zhanlue", "luse", "nuxing") also matches exact full pinyin (1380).
	for _, pair := range [][2]string{
		{"zhanlue", "战略"},
		{"zhanlve", "战略"},
		{"luse", "绿色"},
		{"lvse", "绿色"},
		{"nuxing", "女性"},
		{"nvxing", "女性"},
	} {
		if got := MatchScore(pair[0], pair[1]); got != scoreExactFull {
			t.Errorf("MatchScore(%q, %q) = %d, want %d", pair[0], pair[1], got, scoreExactFull)
		}
	}
}

func TestPolyphones(t *testing.T) {
	cases := []struct {
		target  string
		queries []string
		minTier int
	}{
		{
			target:  "重庆",
			queries: []string{"chongqing", "zhongqing", "cq", "zq"},
			minTier: scoreExactAbbr,
		},
		{
			target:  "网易云音乐",
			queries: []string{"wangyiyunyinyue", "wangyiyunyinle", "wyyyy", "wyyyl"},
			minTier: scoreExactAbbr,
		},
		{
			target:  "中国工商银行",
			queries: []string{"zhongguogongshangyinhang", "zhongguogongshangyinxing", "zggsyh", "zggsyx"},
			minTier: scoreExactAbbr,
		},
		{
			target:  "金融行业分析",
			queries: []string{"jinronghangyefenxi", "jinrongxingyefenxi", "jrhyfx", "jrxyfx"},
			minTier: scoreExactAbbr,
		},
		{
			target:  "技术部网易云音乐",
			queries: []string{"jishubuwangyiyunyinyue", "jsbwyyyy"},
			minTier: scoreExactAbbr,
		},
		{
			target:  "重庆银行",
			queries: []string{"chongqingyinhang", "cqyh", "zhongqingyinxing", "zqyx"},
			minTier: scoreExactAbbr,
		},
	}

	for _, tc := range cases {
		tok := Build(tc.target)
		if len(tok.AltFulls) > maxAltCombos {
			t.Fatalf("Build(%q) AltFulls len %d > %d", tc.target, len(tok.AltFulls), maxAltCombos)
		}
		if len(tok.AltAbbrs) > maxAltCombos {
			t.Fatalf("Build(%q) AltAbbrs len %d > %d", tc.target, len(tok.AltAbbrs), maxAltCombos)
		}
		for _, qStr := range tc.queries {
			score, ok := MatchTokens(PrepareQuery(qStr), tok)
			if !ok || score < tc.minTier {
				t.Errorf("Match(%q, %q) = (%d, %v), want >= %d (Full=%q AltFulls=%v Abbr=%q AltAbbrs=%v)",
					qStr, tc.target, score, ok, tc.minTier, tok.Full, tok.AltFulls, tok.Abbr, tok.AltAbbrs)
			}
		}
	}

	// Substring on polyphone AltFulls: "yinyue" against "网易云音乐" must hit Tier 8 (>= 760), not fuzzy.
	if got := MatchScore("yinyue", "网易云音乐"); got < 760 {
		t.Errorf("MatchScore(\"yinyue\", \"网易云音乐\") = %d, want full-pinyin substring >= 760", got)
	}

	// Exponential explosion guard on 50 consecutive polyphones.
	manyPoly := Build(strings.Repeat("重行乐长调", 10))
	if len(manyPoly.AltFulls) > maxAltCombos || len(manyPoly.AltAbbrs) > maxAltCombos {
		t.Fatalf("polyphone cap breached: AltFulls=%d AltAbbrs=%d", len(manyPoly.AltFulls), len(manyPoly.AltAbbrs))
	}
}

func TestMacOSNFDAndInvalidUTF8(t *testing.T) {
	// macOS APFS NFD decomposed Latin + Chinese filename
	nfdTarget := "Cafe\u0301_Re\u0301sume\u0301_重庆归档.pdf"
	nfcQuery := "café_résumé_重庆归档.pdf"

	if score := MatchScore(nfcQuery, nfdTarget); score != scoreExactLower {
		t.Errorf("NFC query against NFD target score = %d, want %d", score, scoreExactLower)
	}
	if score := MatchScore("Cafe\u0301", "Café"); score != scoreExactLower {
		t.Errorf("NFD query against NFC target score = %d, want %d", score, scoreExactLower)
	}
	if score := MatchScore("cafe", "Cafe\u0301"); score != scoreExactFull {
		t.Errorf("ASCII folded query 'cafe' against NFD 'Cafe\\u0301' score = %d, want %d", score, scoreExactFull)
	}

	// Korean Hangul & Japanese dakuten NFD vs NFC
	if score := MatchScore("\u1100\u1161", "\uAC00"); score != scoreExactLower {
		t.Errorf("Hangul NFD vs NFC score = %d, want %d", score, scoreExactLower)
	}
	if score := MatchScore("\u304B\u3099", "\u304C"); score != scoreExactLower {
		t.Errorf("Kana NFD vs NFC score = %d, want %d", score, scoreExactLower)
	}

	// Non-BMP CJK character fallback via go-pinyin (U+31FD7 -> biang)
	nonBMP := "陕西\U00031FD7\U00031FD7面"
	tokNonBMP := Build(nonBMP)
	if !strings.Contains(tokNonBMP.Full, "biangbiang") {
		t.Errorf("non-BMP fallback Build(%q).Full = %q, expected to contain 'biangbiang'", nonBMP, tokNonBMP.Full)
	}

	// Invalid UTF-8 inputs must never panic and must yield 100% valid UTF-8 strings.
	badInputs := []string{
		"\xff\xfe重\x80庆\xc0\xaf",
		"\xed\xa0\x80\xed\xbf\xbf微信\x99",
		"\x80\x81\xfe\xff",
		"abc\xffdef",
	}
	for _, raw := range badInputs {
		tok := Build(raw)
		if !utf8.ValidString(tok.Lower) || !utf8.ValidString(tok.Full) || !utf8.ValidString(tok.Abbr) {
			t.Fatalf("Build(%x) produced invalid UTF-8: %+v", raw, tok)
		}
		for _, s := range slices.Concat(tok.AltFulls, tok.AltAbbrs) {
			if !utf8.ValidString(s) || !isPureLowerASCIIAlnum(s) {
				t.Fatalf("Build(%x) produced invalid alt %q", raw, s)
			}
		}
		q := PrepareQuery(raw)
		if !utf8.ValidString(q.Norm) || !utf8.ValidString(q.Compact) {
			t.Fatalf("PrepareQuery(%x) produced invalid UTF-8: %+v", raw, q)
		}
		_, _ = MatchTokens(q, tok)
	}

	// Corrupt bytes around "重庆" still cleanly normalize to "重庆".
	if got := MatchScore("chongqing", "\xff重\x80庆\xfe"); got != scoreExactFull {
		t.Errorf("MatchScore on sanitized UTF-8 target = %d, want %d", got, scoreExactFull)
	}
}

func TestScoringLadderAndR12LongWordInvariant(t *testing.T) {
	// Verify all 9 tiers follow strict descending hierarchy.
	tExact := MatchScore("微信", "微信")               // 2000
	tPrefix := MatchScore("微信", "微信开发者工具")         // ~1485
	tFullExact := MatchScore("weixin", "微信")       // 1380
	tAbbrExact := MatchScore("wx", "微信")           // 1300
	tAbbrPrefix := MatchScore("wx", "微信开发者工具")     // ~1170
	tLowerSubstr := MatchScore("微信", "企业微信客户端")    // ~1026
	tFullPrefix := MatchScore("weixin", "微信开发者工具") // ~929
	tFullSubstr := MatchScore("weixin", "企业微信")    // ~832
	tFuzzy := MatchScore("wxkfz", "微信日常开发辅助工具")    // <= 750

	ladder := []struct {
		name  string
		score int
	}{
		{"1.ExactLower", tExact},
		{"2.PrefixLower", tPrefix},
		{"3.ExactFull", tFullExact},
		{"4.ExactAbbr", tAbbrExact},
		{"5.PrefixAbbr", tAbbrPrefix},
		{"6.SubstrLower", tLowerSubstr},
		{"7.PrefixFull", tFullPrefix},
		{"8.SubstrFull", tFullSubstr},
		{"9.FuzzySubseq", tFuzzy},
	}

	for i, item := range ladder {
		if item.score <= 0 {
			t.Fatalf("tier %s failed to match (score=%d)", item.name, item.score)
		}
		if i > 0 && ladder[i-1].score <= item.score {
			t.Errorf("scoring ladder inversion: %s (%d) <= %s (%d)",
				ladder[i-1].name, ladder[i-1].score, item.name, item.score)
		}
	}
	if tFuzzy > 760 {
		t.Fatalf("fuzzy score %d exceeded hard ceiling 760", tFuzzy)
	}

	// R-12 core regression #1: full pinyin "bumenxiangmuguidang" (19 chars)
	// must ALWAYS outrank noisy items containing stray characters.
	qPinyin := PrepareQuery("bumenxiangmuguidang")
	exactArchive := Build("部门项目归档")
	prefixArchive := Build("部门项目归档中心2026")
	substrArchive := Build("历史部门项目归档")
	noisyItems := []string{
		"部门临时项目历史归档",
		"集团总部专门重点项目立项与归档管理",
		"部级门户重点项目年度违规档案",
		"bu-men-extra-xiang-mu-noise-gui-dang-long-tail-padding",
	}

	exactScore, ok := MatchTokens(qPinyin, exactArchive)
	if !ok || exactScore != scoreExactFull {
		t.Fatalf("expected exact full pinyin score %d, got (%d, %v)", scoreExactFull, exactScore, ok)
	}
	prefixScore, _ := MatchTokens(qPinyin, prefixArchive)
	substrScore, _ := MatchTokens(qPinyin, substrArchive)

	for _, noisy := range noisyItems {
		noisyScore, matched := MatchTokens(qPinyin, Build(noisy))
		if matched {
			if noisyScore > 760 {
				t.Fatalf("R-12 violation: noisy fuzzy target %q scored %d (> 760)", noisy, noisyScore)
			}
			if noisyScore >= substrScore || noisyScore >= prefixScore || noisyScore >= exactScore {
				t.Fatalf("R-12 violation: noisy %q (%d) >= exact(%d)/prefix(%d)/substr(%d)",
					noisy, noisyScore, exactScore, prefixScore, substrScore)
			}
		}
	}

	// R-12 core regression #2: 15+ Chinese characters exact/prefix/substring vs long fuzzy streak.
	longExactName := "集团总部二零二六年度部门项目归档管理办法" // 20 Chinese chars
	longPrefixName := "集团总部二零二六年度部门项目归档管理办法修订版"
	longNoisyFuzzy := "集团总部临时二零二六年度各部门重点项目归档综合管理办法"

	sLongExact := MatchScore(longExactName, longExactName)
	sLongPrefix := MatchScore(longExactName, longPrefixName)
	sLongFuzzy := MatchScore(longExactName, longNoisyFuzzy)

	if sLongExact != scoreExactLower {
		t.Fatalf("long exact score = %d, want %d", sLongExact, scoreExactLower)
	}
	if sLongFuzzy <= 0 || sLongFuzzy > 760 {
		t.Fatalf("long noisy fuzzy score = %d, expected in (0, 760]", sLongFuzzy)
	}
	if !(sLongExact > sLongPrefix && sLongPrefix > sLongFuzzy) {
		t.Fatalf("R-12 long Chinese ordering broken: exact=%d prefix=%d fuzzy=%d",
			sLongExact, sLongPrefix, sLongFuzzy)
	}
}

func TestHotPathZeroAllocations(t *testing.T) {
	tokHit := Build("部门项目归档")
	tokPoly := Build("重庆网易云音乐银行")
	tokMiss := Build("系统偏好设置")
	qFull := PrepareQuery("bumenxiangmuguidang")
	qPoly := PrepareQuery("cqwyyyyyh")
	qFuzzy := PrepareQuery("bmxmgd")
	qChinese := PrepareQuery("部门归档")

	allocsPrep := testing.AllocsPerRun(1000, func() {
		q := PrepareQuery("bumenxiangmuguidang")
		if q.Compact == "" {
			t.Fatal("unexpected empty Compact")
		}
	})
	if allocsPrep != 0 {
		t.Fatalf("PrepareQuery(lowercase ASCII) allocs = %v, want 0", allocsPrep)
	}

	allocsMask := testing.AllocsPerRun(1000, func() {
		_ = CharMask("重庆网易云音乐 2026")
	})
	if allocsMask != 0 {
		t.Fatalf("CharMask allocs = %v, want 0", allocsMask)
	}

	allocsMatch := testing.AllocsPerRun(1000, func() {
		_, _ = MatchTokens(qFull, tokMiss)
		_, _ = MatchTokens(qFull, tokHit)
		_, _ = MatchTokens(qPoly, tokPoly)
		_, _ = MatchTokens(qFuzzy, tokHit)
		_, _ = MatchTokens(qChinese, tokHit)
	})
	if allocsMatch != 0 {
		t.Fatalf("MatchTokens hot path allocs = %v, want 0", allocsMatch)
	}
}

func BenchmarkMatchTokensBitmaskReject(b *testing.B) {
	q := PrepareQuery("bumenxiangmuguidang")
	tok := Build("系统偏好设置")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = MatchTokens(q, tok)
	}
}

func BenchmarkMatchTokensHit(b *testing.B) {
	q := PrepareQuery("bumenxiangmuguidang")
	tok := Build("部门项目归档")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = MatchTokens(q, tok)
	}
}

func BenchmarkMatchTokensFuzzy(b *testing.B) {
	q := PrepareQuery("bmxiangmugd")
	tok := Build("部门临时项目历史归档")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = MatchTokens(q, tok)
	}
}

func BenchmarkBuild(b *testing.B) {
	ensureBMP()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Build("重庆市部门项目归档 WeChat 2026")
	}
}

func FuzzBuildAndMatch(f *testing.F) {
	seeds := [][2]string{
		{"weixin", "微信"},
		{"wx", "WeChat 微信"},
		{"chongqing", "重庆银行"},
		{"yinyue", "网易云音乐"},
		{"bumenxiangmuguidang", "部门项目归档"},
		{"bumenxiangmuguidang", "部门临时项目历史归档"},
		{"Cafe\u0301", "Café"},
		{"\xff\xfe重\x80庆", "\xc0\xaf重庆\xff"},
		{"欸战略绿色", "欸战略绿色"},
		{"vsc", "Visual Studio Code"},
		{"   ", "..."},
		{"集团总部二零二六年度部门项目归档管理办法", "集团总部临时二零二六年度部门新项目归档管理办法"},
	}
	for _, s := range seeds {
		f.Add(s[0], s[1])
	}

	f.Fuzz(func(t *testing.T, rawQuery, rawTarget string) {
		tok := Build(rawTarget)
		if !utf8.ValidString(tok.Lower) || !utf8.ValidString(tok.Full) || !utf8.ValidString(tok.Abbr) {
			t.Fatalf("invalid UTF-8 in Tokens: %+v", tok)
		}
		if !isPureLowerASCIIAlnum(tok.Full) || !isPureLowerASCIIAlnum(tok.Abbr) {
			t.Fatalf("non-ASCII alnum in Full=%q or Abbr=%q", tok.Full, tok.Abbr)
		}
		if len(tok.AltFulls) > maxAltCombos || len(tok.AltAbbrs) > maxAltCombos {
			t.Fatalf("polyphone cap exceeded: AltFulls=%d AltAbbrs=%d", len(tok.AltFulls), len(tok.AltAbbrs))
		}
		for _, af := range tok.AltFulls {
			if !utf8.ValidString(af) || !isPureLowerASCIIAlnum(af) {
				t.Fatalf("invalid AltFull %q", af)
			}
		}
		for _, aa := range tok.AltAbbrs {
			if !utf8.ValidString(aa) || !isPureLowerASCIIAlnum(aa) {
				t.Fatalf("invalid AltAbbr %q", aa)
			}
		}

		q := PrepareQuery(rawQuery)
		if !utf8.ValidString(q.Norm) || !utf8.ValidString(q.Compact) {
			t.Fatalf("invalid UTF-8 in Query: %+v", q)
		}

		score, matched := MatchTokens(q, tok)
		if !matched && score != 0 {
			t.Fatalf("unmatched returned non-zero score %d", score)
		}
		if matched && (score < fuzzyBaseScore || score > scoreExactLower) {
			t.Fatalf("matched score %d out of bounds [%d, %d]", score, fuzzyBaseScore, scoreExactLower)
		}

		// Verify bitmask rejection never produces false negatives against unmasked matching.
		if (q.Mask & tok.Mask) != q.Mask {
			unmaskedTok := tok
			unmaskedTok.Mask = ^uint64(0)
			if s2, ok2 := MatchTokens(q, unmaskedTok); ok2 {
				t.Fatalf("bitmask false negative for q=%+v tok=%+v (unmasked score=%d)", q, tok, s2)
			}
		}
	})
}
