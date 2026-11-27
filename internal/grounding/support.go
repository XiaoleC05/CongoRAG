package grounding

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// ── 第二层：引用正文的语义支持度 ──────────────────────────────────
//
// 【第一层漏掉了什么】Verify 只回答"这句话有没有挂一个存在的编号"。它认
// 不出两种最常见的"假引用"：一条真实存在的引用被挂在一句与它无关的话上；
// 或者句子把被引内容的数字、极性改掉了（"召回率上升"写成"下降"、"支持"
// 写成"不支持"）。这两种情况编号全都合法，覆盖率照样 100%。
//
// 【这里的判断有多大分量】这是**词面蕴含**（lexical entailment），不是
// NLI 模型：把句子和被引正文各自切成内容词（中文按二元组、英文按单词），
// 算覆盖率，再用数字一致性和否定极性做否决。它能挡住"引用与句子无关"和
// "数字/极性被改写"，挡不住同义改写（"召回率提升" vs "召回率上升"会被判
// 成覆盖率不足，落到 unsupported 而不是 contradicted）。这样取舍的原因是
// 它不额外调模型、不增加延迟、结果可复现——一个会在每次运行时轻微漂移的
// 判定器没法当闸门用。
//
// 【为什么 contradicted 的门槛比 entailed 高】判"被支持"只要覆盖率够；
// 判"被反驳"意味着我们要指着一个正确的回答说它错了，那必须证据更强：
// 覆盖率要到 contradictionCoverage 以上（证明两者确实在谈同一件事），
// 再叠加数字缺失或极性相反这类硬证据。宁可少判，不可错杀。

const (
	// entailCoverage 是判定"被支持"的内容词覆盖率下限。
	//
	// 0.34 是量出来的经验值：同一件事的复述通常落在 0.35–0.7，借一个编号
	// 说别的事通常落在 0.05–0.2。中间的灰区一律算 unsupported——把不确定
	// 说成确定比漏判更有害。
	entailCoverage = 0.34
	// contradictionCoverage 是判定"被反驳"时要求的最低覆盖率。
	contradictionCoverage = 0.5
	// maxDetailSentenceRunes 是明细里保留的句子长度上限（只影响明细，不影响判定）。
	maxDetailSentenceRunes = 120
)

// Verdict 是一句话相对它所引用正文的判定结果。
type Verdict string

const (
	// VerdictEntailed 表示这句话的主要内容词都能在被引正文里找到。
	VerdictEntailed Verdict = "entailed"
	// VerdictUnsupported 表示覆盖率不够：可能是复述，也可能是引错了地方。
	// 两者在词面层面区分不出来，所以不判死。
	VerdictUnsupported Verdict = "unsupported"
	// VerdictContradicted 表示有硬证据说明句子与被引正文相反：数字对被引
	// 正文里没有出现，或者否定极性与被引正文相反。
	VerdictContradicted Verdict = "contradicted"
)

// Passage 是一条随回答下发的引用的正文。Index 必须与回答里的 [n] 对应，
// 从 1 开始。
type Passage struct {
	Index int
	Text  string
}

// SentenceSupport 是一句的判定明细。它不进 SSE（会让事件体积翻几倍），
// 只由 ExplainSupport 返回给测试、离线评测和排障用。
type SentenceSupport struct {
	Sentence string  `json:"sentence"`
	Refs     []int   `json:"refs"`
	Verdict  Verdict `json:"verdict"`
	Coverage float64 `json:"coverage"`
	Reason   string  `json:"reason"`
}

// Support 是一次语义支持度检查的汇总，随 grounding 事件下发。
type Support struct {
	// Assessed 是带合法引用、因而真正参与语义判断的句子数。
	Assessed int `json:"assessed"`
	// Entailed 是判定为被引正文支持的句子数。
	Entailed int `json:"entailed"`
	// Contradicted 是与被引正文矛盾的句子数（数字不符或极性相反）。
	Contradicted int `json:"contradicted"`
	// Unsupported 是带合法引用但覆盖率不够的句子数。
	Unsupported int `json:"unsupported"`
	// Score 是 Entailed / Assessed，没有可判断的句子时为 0。
	Score float64 `json:"score"`
}

// AssessSupport 给出汇总。没有带合法引用的句子时 Score 为 0 而不是 1——
// "无从判断"不等于"都对"。
func AssessSupport(answer string, passages []Passage) Support {
	details := ExplainSupport(answer, passages)
	out := Support{Assessed: len(details)}
	for _, d := range details {
		switch d.Verdict {
		case VerdictEntailed:
			out.Entailed++
		case VerdictContradicted:
			out.Contradicted++
		default:
			out.Unsupported++
		}
	}
	if out.Assessed > 0 {
		out.Score = round4(float64(out.Entailed) / float64(out.Assessed))
	}
	return out
}

// ExplainSupport 逐句判定，返回明细。
//
// 只有"至少带一个合法编号（1 ≤ n ≤ len(passages)）"的句子会被判断；不带
// 合法编号的句子属于第一层（Verify.Unsupported）的事，不在这里重复记账。
func ExplainSupport(answer string, passages []Passage) []SentenceSupport {
	byIndex := make(map[int]string, len(passages))
	for _, p := range passages {
		if p.Index >= 1 {
			byIndex[p.Index] = p.Text
		}
	}

	var out []SentenceSupport
	for _, sentence := range splitSentences(answer) {
		refs := legalRefs(sentence, len(passages))
		if len(refs) == 0 {
			continue
		}
		out = append(out, judgeSentence(sentence, refs, byIndex))
	}
	return out
}

// legalRefs 抽出句子里落在 [1, n] 范围内的编号，去重并升序。
func legalRefs(sentence string, n int) []int {
	seen := make(map[int]bool)
	var refs []int
	for _, m := range citationRef.FindAllStringSubmatch(sentence, -1) {
		v := 0
		for _, r := range m[1] {
			v = v*10 + int(r-'0')
		}
		if v >= 1 && v <= n && !seen[v] {
			seen[v] = true
			refs = append(refs, v)
		}
	}
	sort.Ints(refs)
	return refs
}

// judgeSentence 是判定的主体：先拼出这句话引用的全部正文，再依次过
// 数字、极性、覆盖率三道。
func judgeSentence(sentence string, refs []int, byIndex map[int]string) SentenceSupport {
	var cited strings.Builder
	for _, r := range refs {
		cited.WriteString(byIndex[r])
		cited.WriteByte(byte(10)) // 换行，避免把引用正文拼成一句
	}
	citedText := cited.String()

	detail := SentenceSupport{Sentence: truncateRunes(sentence, maxDetailSentenceRunes), Refs: refs}

	sentenceTokens := contentTokens(sentence)
	if len(sentenceTokens) == 0 {
		// 只有标点、数字、引用标记的句子没有可判断的内容。
		detail.Verdict = VerdictUnsupported
		detail.Reason = "句子没有可比较的内容词"
		return detail
	}

	citedTokens := make(map[string]struct{}, len(sentenceTokens)*4)
	for _, t := range contentTokens(citedText) {
		citedTokens[t] = struct{}{}
	}
	hit := 0
	for _, t := range sentenceTokens {
		if _, ok := citedTokens[t]; ok {
			hit++
		}
	}
	detail.Coverage = round4(float64(hit) / float64(len(sentenceTokens)))

	// ① 数字：句子里出现的每一个数字都应当能在被引正文里找到。
	if missing := missingNumbers(sentence, citedText); len(missing) > 0 {
		detail.Verdict = VerdictContradicted
		detail.Reason = "数字在被引正文里没有出现：" + strings.Join(missing, "、")
		return detail
	}

	// ② 极性：谈的是同一件事（覆盖率够）却一个带否定一个不带。
	if detail.Coverage >= contradictionCoverage && polarityConflict(sentence, citedText) {
		detail.Verdict = VerdictContradicted
		detail.Reason = "否定极性与被引正文相反"
		return detail
	}

	// ③ 覆盖率。
	if detail.Coverage >= entailCoverage {
		detail.Verdict = VerdictEntailed
		return detail
	}
	detail.Verdict = VerdictUnsupported
	detail.Reason = "引用正文覆盖不到句子的主要内容词"
	return detail
}

// numberPattern 匹配十进制数字；千分位逗号与下划线在取数前先去掉。
var numberPattern = regexp.MustCompile(`[0-9]+(?:\.[0-9]+)?`)

// missingNumbers 返回句子里出现、但被引正文里没有的数字（去重，保持出现顺序）。
func missingNumbers(sentence, cited string) []string {
	citedSet := make(map[string]struct{})
	for _, n := range numbersIn(cited) {
		citedSet[n] = struct{}{}
	}
	var missing []string
	seen := make(map[string]struct{})
	for _, n := range numbersIn(sentence) {
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		if _, ok := citedSet[n]; ok {
			continue
		}
		missing = append(missing, n)
	}
	return missing
}

// numbersIn 取出文本里的数字，先抹掉引用标记与千分位。
func numbersIn(text string) []string {
	clean := citationRef.ReplaceAllString(text, " ")
	clean = thousands.Replace(clean)
	return numberPattern.FindAllString(clean, -1)
}

var thousands = strings.NewReplacer(",", "", "，", "", "_", "", " ", "")

// negationRunes 是否定用字。
//
// 【为什么不直接看"整段里有没有否定词"】一个分块最多 1200 字，里面出现
// 一次"不"的概率很高，但那个"不"跟被判断的这句话没关系。整段取布尔值会
// 让极性检查几乎永远失效。这里只取紧跟在否定词后面的那个二元组——被否定
// 的到底是哪个谓语，这样才说得清。
var negationRunes = map[rune]struct{}{
	'不': {}, '没': {}, '无': {}, '未': {}, '非': {}, '禁': {}, '拒': {}, '否': {},
}

// negatedBigrams 返回被否定的谓语二元组集合，例如"不支持多租户"给出"支持"。
func negatedBigrams(text string) map[string]struct{} {
	rs := []rune(strings.ToLower(text))
	out := make(map[string]struct{})
	for i, r := range rs {
		if _, isNeg := negationRunes[r]; !isNeg {
			continue
		}
		if i+2 >= len(rs) {
			continue
		}
		a, b := rs[i+1], rs[i+2]
		if !unicode.Is(unicode.Han, a) || !unicode.Is(unicode.Han, b) {
			continue
		}
		out[string([]rune{a, b})] = struct{}{}
	}
	return out
}

// polarityConflict 判断两段文本在同一个谓语上是否一个否定一个不否定。
// 两边都否定（或都不否定）不算冲突——"不支持 X"和"不能支持 X"是一回事。
func polarityConflict(sentence, cited string) bool {
	sNeg := negatedBigrams(sentence)
	cNeg := negatedBigrams(cited)
	sTok := tokenSet(contentTokens(sentence))
	cTok := tokenSet(contentTokens(cited))

	for t := range sNeg {
		if _, inCited := cTok[t]; !inCited {
			continue
		}
		if _, bothNegated := cNeg[t]; !bothNegated {
			return true
		}
	}
	for t := range cNeg {
		if _, inSentence := sTok[t]; !inSentence {
			continue
		}
		if _, bothNegated := sNeg[t]; !bothNegated {
			return true
		}
	}
	return false
}

func tokenSet(tokens []string) map[string]struct{} {
	out := make(map[string]struct{}, len(tokens))
	for _, t := range tokens {
		out[t] = struct{}{}
	}
	return out
}

// asciiStop 是英文虚词；只影响覆盖率分母，不影响判定口径。
var asciiStop = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "with": {}, "that": {}, "this": {},
	"from": {}, "are": {}, "was": {}, "were": {}, "will": {}, "can": {},
	"not": {}, "but": {}, "you": {}, "they": {}, "its": {}, "has": {},
	"have": {}, "into": {}, "than": {}, "then": {}, "also": {}, "use": {},
	"used": {}, "using": {}, "one": {}, "all": {}, "any": {}, "our": {},
	"out": {}, "per": {}, "via": {}, "of": {}, "to": {}, "in": {}, "on": {},
	"is": {}, "it": {}, "as": {}, "at": {}, "by": {}, "or": {}, "an": {},
}

// cjkStopRunes 是中文虚词用字。一个二元组里的两个字都在这里，就把这个
// 二元组当虚词丢掉——"的是"、"了这"这类组合不携带内容。
var cjkStopRunes = map[rune]struct{}{
	'的': {}, '了': {}, '和': {}, '与': {}, '及': {}, '或': {}, '在': {},
	'是': {}, '有': {}, '对': {}, '为': {}, '把': {}, '被': {}, '就': {},
	'都': {}, '也': {}, '而': {}, '这': {}, '那': {}, '我': {}, '们': {},
	'你': {}, '它': {}, '他': {}, '她': {}, '个': {}, '些': {}, '种': {}, '一': {},
	'会': {}, '能': {}, '要': {}, '可': {}, '让': {}, '给': {}, '从': {},
	'到': {}, '于': {}, '之': {}, '并': {}, '且': {}, '但': {}, '不': {},
	'没': {}, '无': {}, '等': {}, '吗': {}, '呢': {}, '啊': {}, '吧': {},
	'所': {}, '以': {}, '因': {}, '还': {}, '只': {}, '再': {}, '又': {},
	'很': {}, '更': {}, '最': {},
}

// contentTokens 把文本切成内容词：英文按单词（长度 ≥ 2 且非虚词），中文按
// 相邻二元组（全虚词的组合丢掉）。二元组是中文里最少歧义、又不需要分词
// 词典的切法——单个汉字到处都是，整句又太粗。
func contentTokens(text string) []string {
	lower := strings.ToLower(text)
	var out []string
	var ascii strings.Builder
	var cjk []rune

	flushASCII := func() {
		if ascii.Len() >= 2 {
			w := ascii.String()
			if _, stop := asciiStop[w]; !stop {
				out = append(out, w)
			}
		}
		ascii.Reset()
	}
	flushCJK := func() {
		switch len(cjk) {
		case 0:
		case 1:
			if _, stop := cjkStopRunes[cjk[0]]; !stop {
				out = append(out, string(cjk[0]))
			}
		default:
			for i := 0; i+1 < len(cjk); i += 1 {
				a, b := cjk[i], cjk[i+1]
				_, stopA := cjkStopRunes[a]
				_, stopB := cjkStopRunes[b]
				if stopA && stopB {
					continue
				}
				out = append(out, string([]rune{a, b}))
			}
		}
		cjk = cjk[:0]
	}

	for _, r := range lower {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '.', r == '-':
			flushCJK()
			ascii.WriteRune(r)
		case unicode.Is(unicode.Han, r):
			flushASCII()
			cjk = append(cjk, r)
		default:
			flushASCII()
			flushCJK()
		}
	}
	flushASCII()
	flushCJK()
	return out
}

func truncateRunes(s string, n int) string {
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}

func round4(f float64) float64 {
	return math.Round(f*1e4) / 1e4
}
