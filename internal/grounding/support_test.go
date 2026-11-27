package grounding

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 引用正文取自 evals/corpus/，问题句是它的一种复述——这是"真的被支持"的样子。
const citeCitations = "每一次回答都会带上引用，引用里包含这段内容来自哪份文档、来自文档里的哪一段原文，以及检索阶段给这段内容打的相似度分数。"

const citeHNSW = "它把向量组织成多层图，查询时从稀疏的上层快速跳到目标区域附近，再在稠密的下层做局部搜索。"

func TestAssessSupport_Entailed(t *testing.T) {
	answer := "引用里包含这段内容的来源文档和原文片段，还有检索时给出的相似度分数[1]。"
	got := AssessSupport(answer, []Passage{{Index: 1, Text: citeCitations}})
	require.Equal(t, 1, got.Assessed)
	require.Equal(t, 1, got.Entailed)
	require.Zero(t, got.Contradicted)
	require.Zero(t, got.Unsupported)
	require.Equal(t, 1.0, got.Score)
}

// 引用编号合法，但这句话讲的完全是另一件事——第一层（编号检查）看不出问题。
func TestAssessSupport_FabricatedLink(t *testing.T) {
	answer := "CongoRAG 企业版的授权价格是每年十万元[1]。"
	got := AssessSupport(answer, []Passage{{Index: 1, Text: citeHNSW}})
	require.Equal(t, 1, got.Assessed)
	require.Zero(t, got.Entailed)
	require.Equal(t, 1, got.Unsupported)
	require.Zero(t, got.Score)

	detail := ExplainSupport(answer, []Passage{{Index: 1, Text: citeHNSW}})
	require.Len(t, detail, 1)
	require.Equal(t, VerdictUnsupported, detail[0].Verdict)
	require.Equal(t, []int{1}, detail[0].Refs)
	require.Less(t, detail[0].Coverage, entailCoverage)
}

// 数字被改写：句子的骨架确实来自被引正文，但关键数字对不上。
func TestAssessSupport_NumberMismatch(t *testing.T) {
	const cited = "训练使用 8 块 P100 GPU，一共跑了 12 个小时。"
	answer := "训练使用 64 块 P100 GPU[1]。"
	got := AssessSupport(answer, []Passage{{Index: 1, Text: cited}})
	require.Equal(t, 1, got.Contradicted)
	require.Zero(t, got.Entailed)

	detail := ExplainSupport(answer, []Passage{{Index: 1, Text: cited}})
	require.Equal(t, VerdictContradicted, detail[0].Verdict)
	require.Contains(t, detail[0].Reason, "64")
}

// 极性被改写：同一个主语、同一个谓语，否定词是凭空加上的。
func TestAssessSupport_PolarityFlip(t *testing.T) {
	const cited = "CongoRAG 支持多租户隔离，每个知识库互相看不到。"
	answer := "CongoRAG 不支持多租户隔离[1]。"
	got := AssessSupport(answer, []Passage{{Index: 1, Text: cited}})
	require.Equal(t, 1, got.Contradicted)

	detail := ExplainSupport(answer, []Passage{{Index: 1, Text: cited}})
	require.Equal(t, VerdictContradicted, detail[0].Verdict)
	require.Contains(t, detail[0].Reason, "极性")
}

// 句子引用了一个越界编号：第一层已经记为 unsupported，第二层不重复记账。
func TestAssessSupport_IgnoresIllegalRefs(t *testing.T) {
	answer := "这个结论来自论文第七页[7]。"
	got := AssessSupport(answer, []Passage{{Index: 1, Text: citeCitations}})
	require.Zero(t, got.Assessed)
	require.Zero(t, got.Score)
}

// 一条引用可以被多句话共用；每条自己的覆盖率单独算。
func TestAssessSupport_MultipleSentences(t *testing.T) {
	answer := "引用里包含来源文档和原文片段[1]。企业版授权价格是每年十万元[1]。"
	got := AssessSupport(answer, []Passage{{Index: 1, Text: citeCitations}})
	require.Equal(t, 2, got.Assessed)
	require.Equal(t, 1, got.Entailed)
	require.Equal(t, 1, got.Unsupported)
	require.Equal(t, 0.5, got.Score)
}

func TestVerifyWithPassages_KeepsLegacyFields(t *testing.T) {
	answer := "引用里包含来源文档和原文片段[1]。它还能写诗。"
	passages := []Passage{{Index: 1, Text: citeCitations}}

	legacy := Verify(answer, 1)
	rich := VerifyWithPassages(answer, passages)

	require.Equal(t, legacy.Sentences, rich.Sentences)
	require.Equal(t, legacy.Cited, rich.Cited)
	require.Equal(t, legacy.Unsupported, rich.Unsupported)
	require.Equal(t, legacy.Refs, rich.Refs)
	require.Equal(t, legacy.ValidRefs, rich.ValidRefs)
	require.Equal(t, legacy.Valid, rich.Valid)

	require.NotNil(t, rich.Support)
	require.Equal(t, 1, rich.Support.Assessed)
	require.Equal(t, 1, rich.Support.Entailed)
}

func TestVerifyWithPassages_EmptyAnswerHasZeroSupport(t *testing.T) {
	rich := VerifyWithPassages("", []Passage{{Index: 1, Text: citeCitations}})
	require.False(t, rich.Valid)
	require.NotNil(t, rich.Support)
	require.Zero(t, rich.Support.Assessed)
	require.Zero(t, rich.Support.Score)
}

func TestContentTokens_DropsFunctionWords(t *testing.T) {
	tokens := contentTokens("的是一个和")
	require.Empty(t, tokens)

	tokens = contentTokens("向量索引")
	require.Contains(t, tokens, "向量")
	require.Contains(t, tokens, "量索")
	require.Contains(t, tokens, "索引")
}
