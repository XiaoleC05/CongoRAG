// 科研助手特色能力的端点：检索调试、翻译、CSV 可视化，还有写作 Copilot、
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/XiaoleC05/CongoRAG/internal/domain"
	"github.com/XiaoleC05/CongoRAG/internal/knowledge"
	"github.com/XiaoleC05/CongoRAG/internal/platform"
	"github.com/XiaoleC05/CongoRAG/internal/prompt"
	"github.com/XiaoleC05/CongoRAG/internal/visualize"
)

// TranslateText 翻译一段论文文本（科研助手 M3 阅读器翻译）。
func (s *Server) TranslateText(c *gin.Context) {
	var req TranslateRequest
	if !s.bindJSON(c, &req) {
		return
	}
	target := ""
	if req.TargetLang != nil {
		target = *req.TargetLang
	}
	out, err := s.deps.LLM.Translate(c.Request.Context(), req.Text, target)
	if err != nil {
		s.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, TranslateResponse{Translation: out})
}

// VisualizeCSV 把 CSV 转成图表描述、Mermaid/TikZ 代码与 Figure Caption（M6）。
func (s *Server) VisualizeCSV(c *gin.Context) {
	var req VisualizeRequest
	if !s.bindJSON(c, &req) {
		return
	}
	chartType := "auto"
	if req.ChartType != nil {
		chartType = string(*req.ChartType)
	}
	title := ""
	if req.Title != nil {
		title = *req.Title
	}
	res, err := visualize.Build(req.Csv, chartType, title)
	if err != nil {
		s.fail(c, err)
		return
	}
	// 图注先给确定性兜底，再用模型润色；模型不可用不影响图表/代码产出。
	if polished, cerr := s.figureCaption(c.Request.Context(), res.Chart, res.Caption); cerr == nil && strings.TrimSpace(polished) != "" {
		res.Caption = strings.TrimSpace(polished)
	}
	series := make([]VisualizeSeries, 0, len(res.Chart.Series))
	for _, ss := range res.Chart.Series {
		series = append(series, VisualizeSeries{Name: ss.Name, Values: ss.Values})
	}
	c.JSON(http.StatusOK, VisualizeResult{
		Table: VisualizeTable{Headers: res.Table.Headers, Rows: res.Table.Rows},
		Chart: VisualizeChart{
			Type:       VisualizeChartType(res.Chart.Type),
			Title:      res.Chart.Title,
			YLabel:     res.Chart.YLabel,
			Categories: res.Chart.Categories,
			Series:     series,
		},
		Mermaid:    res.Mermaid,
		Tikz:       res.TikZ,
		Matplotlib: res.Matplotlib,
		Caption:    res.Caption,
	})
}

// figureCaption 让模型把"图表数据摘要"润色成一句学术图注。
func (s *Server) figureCaption(ctx context.Context, chart visualize.Chart, fallback string) (string, error) {
	data, err := json.Marshal(chart)
	if err != nil {
		return "", err
	}
	system := prompt.MustRender("caption.system", nil)
	user := "图表数据（JSON）：\n" + string(data) + "\n\n确定性草稿（可改写但不要偏离数据）：\n" + fallback
	return s.deps.LLM.Generate(ctx, system, user)
}

// GetCitationSurvey 基于引用图谱生成领域综述与 Future Work（M5 加分项）。
func (s *Server) GetCitationSurvey(c *gin.Context, id openapi_types.UUID) {
	var req CitationSurveyRequest
	if !s.bindJSON(c, &req) {
		return
	}
	ctx := c.Request.Context()
	graph, err := s.deps.Knowledge.CitationGraph(ctx, id)
	if err != nil {
		s.fail(c, err)
		return
	}
	if len(graph.Nodes) == 0 {
		s.fail(c, fmt.Errorf("知识库里没有 ready 文档，无法生成综述: %w", platform.ErrInvalid))
		return
	}
	focus := ""
	if req.Focus != nil {
		focus = strings.TrimSpace(*req.Focus)
	}

	filename := make(map[uuid.UUID]string, len(graph.Nodes))
	var docs strings.Builder
	for i, node := range graph.Nodes {
		filename[node.DocumentID] = node.Filename
		if i >= 10 {
			continue
		}
		chunks, cerr := s.deps.Knowledge.ChunksPreview(ctx, node.DocumentID, 2)
		if cerr != nil {
			continue
		}
		label := node.Filename
		if strings.TrimSpace(node.Title) != "" {
			label = node.Title + "（" + node.Filename + "）"
		}
		if year := arxivYearFromFilename(node.Filename); year != "" {
			label += "（" + year + " 年）"
		}
		docs.WriteString("### " + label + "\n")
		docs.WriteString(excerptChunks(chunks, 700))
		docs.WriteString("\n\n")
	}
	var rels strings.Builder
	for _, e := range graph.Edges {
		rels.WriteString("- " + filename[e.From] + " 引用了 " + filename[e.To] + "（" + strconv.Itoa(e.Weight) + " 条参考文献）\n")
	}
	system := prompt.MustRender("survey.system", nil)
	user := prompt.MustRender("survey.user", map[string]string{
		"focus":     focus,
		"docs":      docs.String(),
		"relations": rels.String(),
	})
	markdown, err := s.deps.LLM.Generate(ctx, system, user)
	if err != nil {
		s.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, CitationSurvey{Markdown: markdown})
}

// arxivYearFromFilename 从 arXiv ID 文件名（YYMM.NNNNN.pdf）推断发表年份，
// 供引用图谱综述的时间线提示使用；不是 arXiv 文件就返回空。
func arxivYearFromFilename(name string) string {
	base := strings.TrimSuffix(name, filepath.Ext(name))
	parts := strings.SplitN(base, ".", 2)
	if len(parts) != 2 || len(parts[0]) != 4 {
		return ""
	}
	yy, err := strconv.Atoi(parts[0][:2])
	if err != nil {
		return ""
	}
	if yy < 50 {
		return strconv.Itoa(2000 + yy)
	}
	return strconv.Itoa(1900 + yy)
}

// SearchKnowledgeBase 是检索调试视图（Hit Testing，issue #77）的后端。
func (s *Server) SearchKnowledgeBase(c *gin.Context, id openapi_types.UUID) {
	var req KnowledgeSearchRequest
	if !s.bindJSON(c, &req) {
		return
	}

	if _, err := s.deps.Knowledge.Get(c.Request.Context(), id); err != nil {
		s.fail(c, err)
		return
	}

	topK := knowledgeSearchDefaultTopK
	if req.TopK != nil {
		topK = *req.TopK
	}
	// 越界直接返回 400，不做静默夹取。夹取会让调试视图显示"只命中这么多"，
	if topK < 1 || topK > knowledgeSearchMaxTopK {
		s.fail(c, fmt.Errorf("topK must be between 1 and %d, got %d: %w",
			knowledgeSearchMaxTopK, topK, platform.ErrInvalid))
		return
	}

	chunks, mode, err := s.deps.Retrieval.SearchDebug(c.Request.Context(), domain.SearchRequest{
		KnowledgeBaseID: id, Text: req.Query, TopK: topK,
	})
	if err != nil {
		s.fail(c, err)
		return
	}

	searchMode := KnowledgeSearchResultMode(mode)
	c.JSON(http.StatusOK, KnowledgeSearchResult{Hits: toAPIKnowledgeHits(chunks), Mode: &searchMode})
}

// GenerateWritingDraft 基于知识库检索结果生成写作草稿（科研助手 M6）。
func (s *Server) GenerateWritingDraft(c *gin.Context, id openapi_types.UUID) {
	var req WritingRequest
	if !s.bindJSON(c, &req) {
		return
	}
	if _, err := s.deps.Knowledge.Get(c.Request.Context(), id); err != nil {
		s.fail(c, err)
		return
	}

	topK := writingDefaultTopK
	if req.TopK != nil {
		topK = *req.TopK
	}
	if topK < writingMinTopK || topK > writingMaxTopK {
		s.fail(c, fmt.Errorf("topK must be between %d and %d, got %d: %w",
			writingMinTopK, writingMaxTopK, topK, platform.ErrInvalid))
		return
	}

	chunks, err := s.deps.Retrieval.Search(c.Request.Context(), domain.SearchRequest{
		KnowledgeBaseID: id, Text: req.Topic, TopK: topK,
	})
	if err != nil {
		s.fail(c, err)
		return
	}

	// 没有证据时不去调模型：返回固定说明 + 空引用，和聊天拒答同一个原则。
	if len(chunks) == 0 {
		c.JSON(http.StatusOK, WritingResponse{
			Draft:     "没有在当前知识库里检索到与主题相关的内容，因此没有生成草稿。可以换一个主题，或先上传相关论文。",
			Citations: []KnowledgeSearchHit{},
		})
		return
	}

	system, user := buildWritingPrompt(string(req.Kind), req.Topic, chunks)
	draft, err := s.deps.LLM.Generate(c.Request.Context(), system, user)
	if err != nil {
		s.fail(c, err)
		return
	}
	graphviz := writingGraphviz(string(req.Kind))
	c.JSON(http.StatusOK, WritingResponse{
		Draft:     draft,
		Citations: toAPIKnowledgeHits(chunks),
		Graphviz:  &graphviz,
	})
}

// ComparePapers 生成多篇论文的对比分析（科研助手 A6）。
func (s *Server) ComparePapers(c *gin.Context, id openapi_types.UUID) {
	var req CompareRequest
	if !s.bindJSON(c, &req) {
		return
	}
	ctx := c.Request.Context()
	if _, err := s.deps.Knowledge.Get(ctx, id); err != nil {
		s.fail(c, err)
		return
	}

	topK := compareDefaultTopK
	if req.TopK != nil {
		topK = *req.TopK
	}
	if topK < compareMinTopK || topK > compareMaxTopK {
		s.fail(c, fmt.Errorf("topK must be between %d and %d, got %d: %w",
			compareMinTopK, compareMaxTopK, topK, platform.ErrInvalid))
		return
	}

	selected, err := selectCompareDocuments(ctx, id, req.DocumentIds, topK, s.deps.Knowledge.GetDocument)
	if err != nil {
		s.fail(c, err)
		return
	}
	search := domain.SearchRequest{KnowledgeBaseID: id, Text: req.Question, TopK: topK}
	var chunks []domain.Chunk
	if len(selected) == 0 {
		chunks, err = s.deps.Retrieval.Search(ctx, search)
	} else {
		ids := make([]uuid.UUID, 0, len(selected))
		for _, source := range selected {
			ids = append(ids, source.DocumentId)
		}
		chunks, err = s.deps.Retrieval.SearchDocuments(ctx, search, ids)
	}
	if err != nil {
		s.fail(c, err)
		return
	}
	result, err := compareWithEvidence(ctx, req.Question, selected, chunks, s.deps.LLM.Generate)
	if err != nil {
		s.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, result)
}

func selectCompareDocuments(ctx context.Context, kbID uuid.UUID, ids *[]openapi_types.UUID, topK int,
	getDocument func(context.Context, uuid.UUID) (*knowledge.Document, error),
) ([]CompareSource, error) {
	if ids == nil {
		return nil, nil
	}
	if len(*ids) < compareMinDocuments || len(*ids) > compareMaxDocuments || len(*ids) > topK {
		return nil, fmt.Errorf("请选择 2 到 4 份文档，且文档数须在片段数上限内: %w", platform.ErrInvalid)
	}
	seen := make(map[uuid.UUID]bool, len(*ids))
	for _, docID := range *ids {
		if docID == uuid.Nil || seen[docID] {
			return nil, fmt.Errorf("请选择不同的有效文档: %w", platform.ErrInvalid)
		}
		seen[docID] = true
	}
	out := make([]CompareSource, 0, len(*ids))
	for _, docID := range *ids {
		doc, err := getDocument(ctx, docID)
		if err != nil && !errors.Is(err, platform.ErrNotFound) {
			return nil, err
		}
		if doc == nil || doc.KnowledgeBaseID != kbID || doc.Status != knowledge.StatusReady {
			return nil, fmt.Errorf("只能对比当前知识库里已完成索引的文档: %w", platform.ErrInvalid)
		}
		out = append(out, CompareSource{DocumentId: docID, Filename: doc.Filename})
	}
	return out, nil
}

func compareWithEvidence(ctx context.Context, question string, selected []CompareSource, chunks []domain.Chunk,
	generate func(context.Context, string, string) (string, error),
) (CompareResponse, error) {
	sources := make([]CompareSource, len(selected), len(selected)+len(chunks))
	copy(sources, selected)
	byDoc := make(map[uuid.UUID]int, len(sources))
	for i, source := range sources {
		byDoc[source.DocumentId] = i
	}
	for _, chunk := range chunks {
		i, ok := byDoc[chunk.DocumentID]
		if !ok {
			i = len(sources)
			byDoc[chunk.DocumentID] = i
			sources = append(sources, CompareSource{DocumentId: chunk.DocumentID, Filename: chunk.Filename})
		}
		sources[i].Retrieved++
	}

	result := CompareResponse{Citations: toAPIKnowledgeHits(chunks), Sources: &sources}
	insufficient := len(sources) < compareMinDocuments
	for _, source := range sources {
		insufficient = insufficient || source.Retrieved == 0
	}
	if insufficient {
		result.Answer = "当前没有来自至少两份文档的检索片段，无法生成多篇对比。请补充文献，或调整问题后重试。"
		if len(selected) > 0 {
			result.Answer = "选中的文档里有未检索到片段的来源，本次没有生成对比。请检查文档状态，或调整问题后重试。"
		}
		result.InsufficientEvidence = &insufficient
		return result, nil
	}

	system, user := buildComparePrompt(question, chunks)
	answer, err := generate(ctx, system, user)
	if err != nil {
		return CompareResponse{}, err
	}
	// 只统计不同的合法编号。它能说明来源是否用过，不能替代人工核对。
	seen := make(map[int]bool)
	invalidRef := false
	for _, match := range compareReference.FindAllStringSubmatch(answer, -1) {
		n, err := strconv.Atoi(match[1])
		if err != nil || n < 1 || n > len(chunks) {
			invalidRef = true
			continue
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		sources[byDoc[chunks[n-1].DocumentID]].Cited++
	}
	citedDocuments := 0
	uncitedSelected := false
	for i, source := range sources {
		if source.Cited > 0 {
			citedDocuments++
		} else if i < len(selected) {
			uncitedSelected = true
		}
	}
	if invalidRef || citedDocuments < compareMinDocuments || uncitedSelected {
		blocked := true
		result.UnverifiedAnswer = &blocked
		result.Answer = "模型回答未通过引用检查，未展示生成的对照表。可以查看下方的文献片段，或调整问题后重试。"
		return result, nil
	}
	result.Answer = answer
	return result, nil
}

var compareReference = regexp.MustCompile(`\[([0-9]+)\]`)

// buildComparePrompt 拼"多篇对比"的提示词。
func buildComparePrompt(question string, chunks []domain.Chunk) (system, user string) {
	// 证据块仍由这里按 citations 顺序拼：[n] 的编号必须与返回给前端的
	var evidence strings.Builder
	for i, ch := range chunks {
		fmt.Fprintf(&evidence, "\n[%d] ", i+1)
		if ch.PageStart > 0 {
			fmt.Fprintf(&evidence, "（%s 第 %d 页）", ch.Filename, ch.PageStart)
		} else {
			fmt.Fprintf(&evidence, "（%s）", ch.Filename)
		}
		evidence.WriteString(ch.Content)
	}
	system = prompt.MustRender("compare.system", nil)
	user = prompt.MustRender("compare.user", map[string]string{
		"question": question,
		"evidence": evidence.String(),
	})
	return system, user
}

// 多篇对比的 topK 边界（与契约里的 minimum/maximum 一致）。
const (
	compareDefaultTopK  = 8
	compareMinTopK      = 2
	compareMaxTopK      = 12
	compareMinDocuments = 2
	compareMaxDocuments = 4
)

// buildWritingPrompt 把 kind/topic/检索片段拼成一次写作请求。
func buildWritingPrompt(kind, topic string, chunks []domain.Chunk) (system, user string) {
	// 体例任务文本也是提示词资产（writing.task.*）；未知体例退回「相关工作」，
	// 与 v6.2.0 的 default 分支行为一致。
	task, err := prompt.WritingTaskText(kind)
	if err != nil {
		task = prompt.MustRender("writing.task.related_work", nil)
	}

	var evidence strings.Builder
	for i, ch := range chunks {
		fmt.Fprintf(&evidence, "\n[%d] %s", i+1, ch.Content)
		if ch.PageStart > 0 {
			fmt.Fprintf(&evidence, "（%s 第 %d 页）", ch.Filename, ch.PageStart)
		}
	}
	system = prompt.MustRender("writing.system", nil)
	user = prompt.MustRender("writing.user", map[string]string{
		"topic":    topic,
		"task":     task,
		"evidence": evidence.String(),
	})
	return system, user
}

// writingGraphviz 生成论文框架的 Graphviz DOT 脚本（M6 的拓扑图输出之一）。
// 不依赖模型：结构来自体例本身，保证"没有模型也有可渲染的图"。
func writingGraphviz(kind string) string {
	sections := []string{"Abstract", "Introduction", "Related Work", "Method", "Experiments", "Conclusion", "References"}
	if kind == "related_work" {
		sections = []string{"Topic", "Related Work", "Gap", "References"}
	} else if kind == "summary" {
		sections = []string{"Topic", "Key Methods", "Results", "Takeaway"}
	} else if kind == "outline" {
		sections = []string{"Title", "Section 1", "Section 2", "Section 3", "References"}
	}
	var b strings.Builder
	b.WriteString("digraph paper_framework {\n  rankdir=LR;\n  node [shape=box, style=rounded, fontname=\"Microsoft YaHei\"];\n")
	for i, sec := range sections {
		fmt.Fprintf(&b, "  s%d [label=%q];\n", i, sec)
		if i > 0 {
			fmt.Fprintf(&b, "  s%d -> s%d;\n", i-1, i)
		}
	}
	b.WriteString("}\n")
	return b.String()
}

// 写作 Copilot 的 topK 边界（与契约里的 minimum/maximum 一致）。
const (
	writingDefaultTopK = 6
	writingMinTopK     = 1
	writingMaxTopK     = 10
)

// 检索调试的 topK 边界。契约里的 min/max 与它们必须一致，
// 那一处是给客户端看的声明，这一处才是强制点。
const (
	knowledgeSearchDefaultTopK = 5
	knowledgeSearchMaxTopK     = 50
)
