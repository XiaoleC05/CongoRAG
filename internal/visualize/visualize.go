// Package visualize 把用户上传的 CSV 变成"可直接用于论文的图表描述"（科研助手 M6）。
//
// 为什么在 Go 里做而不用 Python/pandas：图表需求只有三类（折线/柱状/雷达）、
// 数据规模是论文表格级（几十行），解析 + 选列 + 生成 Mermaid/TikZ 代码
// 用标准库 encoding/csv 就够；再起一个 Python 服务只为画图不值得。
// 真正的"画图"交给前端 SVG（无需图表库）和学术工具（Mermaid/TikZ 代码）。
package visualize

import (
	"encoding/csv"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/XiaoleC05/CongoRAG/internal/platform"
)

// 输入上限与赛题场景匹配：论文表格几十行、十几列；超过说明不是"图表数据"。
const (
	maxRows = 2000
	maxCols = 30
)

// Table 是解析后的原始表格（保留字符串，前端按原样展示）。
type Table struct {
	Headers []string   `json:"headers"`
	Rows    [][]string `json:"rows"`
}

// Series 是一条数值列（图例的一项）。
type Series struct {
	Name   string    `json:"name"`
	Values []float64 `json:"values"`
}

// Chart 是前端画图 / 生成代码所需的最小图表描述。
type Chart struct {
	Type       string   `json:"type"` // line | bar | radar
	Title      string   `json:"title"`
	YLabel     string   `json:"yLabel"`
	Categories []string `json:"categories"`
	Series     []Series `json:"series"`
}

// Result 是一次可视化生成的全部产物。
type Result struct {
	Table      Table  `json:"table"`
	Chart      Chart  `json:"chart"`
	Mermaid    string `json:"mermaid"`
	TikZ       string `json:"tikz"`
	Matplotlib string `json:"matplotlib"`
	Caption    string `json:"caption"`
}

// Build 解析 CSV 并生成图表描述、Mermaid/TikZ 代码与兜底图注。
//
// caption 的最终版由调用方用 LLM 润色（学术图注需要读得懂数据），这里的
// FallbackCaption 保证"模型不可用也有可用输出"。
func Build(csvText, chartType, title string) (*Result, error) {
	if strings.TrimSpace(csvText) == "" {
		return nil, fmt.Errorf("CSV 内容为空: %w", platform.ErrInvalid)
	}
	if len(csvText) > 2<<20 {
		return nil, fmt.Errorf("CSV 超过 2MB，请只保留要画图的表格: %w", platform.ErrInvalid)
	}
	headers, rows, err := parseCSV(csvText)
	if err != nil {
		return nil, err
	}
	table := Table{Headers: headers, Rows: rows}

	categories, numericCols, err := inferColumns(headers, rows)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(title) == "" {
		title = "数据图表"
	}
	chart := Chart{
		Type:       normalizeChartType(chartType, categories),
		Title:      title,
		YLabel:     "值",
		Categories: categories,
	}
	for _, col := range numericCols {
		series := Series{Name: headers[col], Values: make([]float64, 0, len(rows))}
		for _, row := range rows {
			v, ok := parseFloat(row[col])
			if !ok {
				return nil, fmt.Errorf("列 %s 含无法绘制的数值: %w", headers[col], platform.ErrInvalid)
			}
			if chart.Type == "radar" && v < 0 {
				return nil, fmt.Errorf("雷达图的半径不能表示负值，请选择折线图或柱状图: %w", platform.ErrInvalid)
			}
			series.Values = append(series.Values, v)
		}
		if len(series.Values) > 0 {
			chart.Series = append(chart.Series, series)
		}
	}
	if len(chart.Series) == 0 {
		return nil, fmt.Errorf("CSV 里没有可绘制的数值列: %w", platform.ErrInvalid)
	}

	return &Result{
		Table:      table,
		Chart:      chart,
		Mermaid:    mermaid(chart),
		TikZ:       tikz(chart),
		Matplotlib: matplotlib(chart),
		Caption:    FallbackCaption(chart),
	}, nil
}

// parseCSV 读表并把"首行是否是表头"的猜测做掉。
func parseCSV(text string) ([]string, [][]string, error) {
	reader := csv.NewReader(strings.NewReader(strings.TrimPrefix(text, "\ufeff")))
	reader.FieldsPerRecord = -1
	reader.TrimLeadingSpace = true
	records, err := reader.ReadAll()
	if err != nil {
		return nil, nil, fmt.Errorf("解析 CSV 失败: %w", platform.ErrInvalid)
	}
	if len(records) == 0 {
		return nil, nil, fmt.Errorf("CSV 没有数据行: %w", platform.ErrInvalid)
	}
	if len(records) > maxRows+1 {
		return nil, nil, fmt.Errorf("CSV 超过 %d 行，请先做汇总: %w", maxRows, platform.ErrInvalid)
	}
	if len(records[0]) > maxCols {
		return nil, nil, fmt.Errorf("CSV 超过 %d 列: %w", maxCols, platform.ErrInvalid)
	}

	first := records[0]
	hasHeader := true
	for _, cell := range first {
		if _, ok := parseFloat(cell); ok {
			hasHeader = false
			break
		}
	}
	headers := make([]string, len(first))
	rows := records
	if hasHeader {
		for i, h := range first {
			h = strings.TrimSpace(h)
			if h == "" {
				h = fmt.Sprintf("列%d", i+1)
			}
			headers[i] = h
		}
		rows = records[1:]
	} else {
		for i := range first {
			headers[i] = fmt.Sprintf("列%d", i+1)
		}
	}
	if len(rows) == 0 {
		return nil, nil, fmt.Errorf("CSV 只有表头没有数据行: %w", platform.ErrInvalid)
	}
	// 短行补空，长行截断：CSV 尾逗号/缺列很常见，不该因此整张表失败。
	for i, row := range rows {
		if len(row) < len(headers) {
			padded := make([]string, len(headers))
			copy(padded, row)
			rows[i] = padded
		} else if len(row) > len(headers) {
			rows[i] = row[:len(headers)]
		}
	}
	return headers, rows, nil
}

// inferColumns 选类别列（第一个非数值列）与数值列。
func inferColumns(headers []string, rows [][]string) ([]string, []int, error) {
	categories := make([]string, len(rows))
	numCols := make([]int, 0, len(headers))
	catCol := -1
	for col := range headers {
		numeric := 0
		for _, row := range rows {
			if _, ok := parseFloat(row[col]); ok {
				numeric++
			}
		}
		if numeric == len(rows) {
			numCols = append(numCols, col)
		} else if catCol == -1 && numeric == 0 {
			catCol = col
		}
	}
	if len(numCols) == 0 {
		return nil, nil, fmt.Errorf("CSV 里没有数值列: %w", platform.ErrInvalid)
	}
	if len(numCols) > 1 && numCols[0] == 0 && isIndexLabel(headers[0]) {
		catCol = 0
		numCols = numCols[1:]
	}
	if catCol >= 0 {
		for i, row := range rows {
			categories[i] = strings.TrimSpace(row[catCol])
		}
	} else {
		for i := range rows {
			categories[i] = strconv.Itoa(i + 1)
		}
	}
	return categories, numCols, nil
}

func isIndexLabel(header string) bool {
	switch strings.ToLower(strings.TrimSpace(header)) {
	case "step", "steps", "epoch", "epochs", "year", "iteration", "iterations",
		"序号", "步数", "迭代", "迭代步", "轮次", "年份", "时间":
		return true
	}
	return false
}

// normalizeChartType 把 auto 解析成 line/bar：横轴是有序数字（如年份/迭代步）
// 时折线更能表达趋势，否则柱状更稳。雷达图要求至少 3 个类别。
func normalizeChartType(kind string, categories []string) string {
	switch kind {
	case "line", "bar", "radar":
		if kind == "radar" && len(categories) < 3 {
			return "bar"
		}
		return kind
	}
	numericAxis := true
	prev := math.Inf(-1)
	for _, c := range categories {
		v, err := strconv.ParseFloat(strings.TrimSpace(c), 64)
		if err != nil {
			numericAxis = false
			break
		}
		if v < prev {
			numericAxis = false
			break
		}
		prev = v
	}
	if numericAxis {
		return "line"
	}
	return "bar"
}

// mermaid 让所有序列共用一张图和同一纵轴。命名序列使用 Mermaid 11.17 的图例语法。
func mermaid(chart Chart) string {
	var b strings.Builder
	low, high := axisBounds(chart)
	if chart.Type == "radar" {
		b.WriteString("radar-beta\n")
		fmt.Fprintf(&b, "  title %s\n", mermaidLabel(chart.Title))
		b.WriteString("  axis ")
		for i, label := range chart.Categories {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "a%d[%s]", i+1, mermaidLabel(label))
		}
		b.WriteByte('\n')
		for i, s := range chart.Series {
			fmt.Fprintf(&b, "  curve s%d[%s]{%s}\n", i+1, mermaidLabel(s.Name), mermaidNumbers(s.Values))
		}
		fmt.Fprintf(&b, "  min 0\n  max %s\n  showLegend true\n", decimal(high))
		return b.String()
	}
	b.WriteString("---\nconfig:\n  xyChart:\n    showLegend: true\n---\n")
	b.WriteString("xychart-beta\n")
	fmt.Fprintf(&b, "    title %s\n", mermaidLabel(chart.Title))
	b.WriteString("    x-axis [")
	for i, label := range chart.Categories {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(mermaidLabel(label))
	}
	b.WriteString("]\n")
	fmt.Fprintf(&b, "    y-axis %s %s --> %s\n", mermaidLabel(chart.YLabel), decimal(low), decimal(high))
	for _, s := range chart.Series {
		fmt.Fprintf(&b, "    %s %s [%s]\n", chart.Type, mermaidLabel(s.Name), mermaidNumbers(s.Values))
	}
	return b.String()
}

func axisBounds(chart Chart) (low, high float64) {
	for _, s := range chart.Series {
		for _, v := range s.Values {
			low, high = min(low, v), max(high, v)
		}
	}
	if low == high {
		high = 1
	}
	return low, high
}

func decimal(value float64) string {
	if value == 0 {
		return "0"
	}
	return strconv.FormatFloat(value, 'f', -1, 64)
}

func mermaidNumbers(values []float64) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = decimal(v)
	}
	return strings.Join(parts, ", ")
}

func mermaidLabel(text string) string {
	return `"` + strings.ReplaceAll(strings.Join(strings.Fields(text), " "), `"`, "'") + `"`
}

// tikz 用行号定位横轴，保留 CSV 标签，并避免含逗号的标签破坏坐标语法。
func tikz(chart Chart) string {
	var b strings.Builder
	b.WriteString("% \\usepackage{pgfplots}\n")
	radar := chart.Type == "radar"
	axis := "axis"
	if radar {
		b.WriteString("% \\usepgfplotslibrary{polar}\n")
		axis = "polaraxis"
	}
	fmt.Fprintf(&b, "\\begin{tikzpicture}\n\\begin{%s}[\n", axis)
	if chart.Type == "bar" {
		b.WriteString("  ybar, enlarge x limits=0.18,\n")
	}
	low, high := axisBounds(chart)
	fmt.Fprintf(&b, "  width=0.8\\linewidth, height=6cm, ymin=%s, ymax=%s,\n", decimal(low), decimal(high))
	fmt.Fprintf(&b, "  title={%s},\n", escapeTeX(chart.Title))
	if !radar {
		fmt.Fprintf(&b, "  ylabel={%s},\n", escapeTeX(chart.YLabel))
	}
	position := func(i int) string {
		if radar {
			return strconv.FormatFloat(360*float64(i)/float64(len(chart.Categories)), 'g', 12, 64)
		}
		return strconv.Itoa(i)
	}
	b.WriteString("  xtick={")
	for i := range chart.Categories {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(position(i))
	}
	b.WriteString("},\n  xticklabels={")
	for i, c := range chart.Categories {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "{%s}", escapeTeX(c))
	}
	b.WriteString("}, legend pos=outer north east,\n]\n")
	for _, s := range chart.Series {
		b.WriteString("\\addplot+")
		if chart.Type != "bar" {
			b.WriteString("[sharp plot, mark=*]")
		}
		b.WriteString(" coordinates {")
		for i, v := range s.Values {
			if i > 0 {
				b.WriteString(" ")
			}
			fmt.Fprintf(&b, "(%s,%s)", position(i), decimal(v))
		}
		if radar {
			fmt.Fprintf(&b, " (360,%s)", decimal(s.Values[0]))
		}
		b.WriteString("};\n")
		fmt.Fprintf(&b, "\\addlegendentry{%s}\n", escapeTeX(s.Name))
	}
	fmt.Fprintf(&b, "\\end{%s}\n\\end{tikzpicture}", axis)
	return b.String()
}

// FallbackCaption 是模型不可用时的图注：包含图表类型、变量与极值信息。
func FallbackCaption(chart Chart) string {
	if len(chart.Series) == 0 {
		return ""
	}
	s := chart.Series[0]
	maxIdx, minIdx := 0, 0
	for i, v := range s.Values {
		if v > s.Values[maxIdx] {
			maxIdx = i
		}
		if v < s.Values[minIdx] {
			minIdx = i
		}
	}
	maxCat, minCat := "", ""
	if maxIdx < len(chart.Categories) {
		maxCat = chart.Categories[maxIdx]
	}
	if minIdx < len(chart.Categories) {
		minCat = chart.Categories[minIdx]
	}
	kind := map[string]string{"line": "折线图", "bar": "柱状图", "radar": "雷达图"}[chart.Type]
	if kind == "" {
		kind = "图表"
	}
	return fmt.Sprintf("%s：%s。横轴为类别（%s 至 %s），纵轴为%s；%s 在 %s 处达到最大值 %.4g，在 %s 处为最小值 %.4g%s。",
		kind, chart.Title, firstOrEmpty(chart.Categories), lastOrEmpty(chart.Categories), chart.YLabel,
		s.Name, maxCat, s.Values[maxIdx], minCat, s.Values[minIdx],
		extraSeries(chart.Series))
}

func extraSeries(series []Series) string {
	if len(series) <= 1 {
		return ""
	}
	names := make([]string, 0, len(series)-1)
	for _, s := range series[1:] {
		names = append(names, s.Name)
	}
	return "；同图还包含 " + strings.Join(names, "、")
}

func firstOrEmpty(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}
func lastOrEmpty(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[len(v)-1]
}

func parseFloat(s string) (float64, bool) {
	s = strings.TrimSpace(strings.TrimSuffix(s, "%"))
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.ReplaceAll(s, ",", ""), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func escapeTeX(s string) string {
	r := strings.NewReplacer("\\", "\\textbackslash{}", "_", "\\_", "&", "\\&", "%", "\\%", "#", "\\#",
		"$", "\\$", "{", "\\{", "}", "\\}", "^", "\\textasciicircum{}", "~", "\\textasciitilde{}")
	return r.Replace(strings.Join(strings.Fields(s), " "))
}

// matplotlib 生成可直接运行的 Python/Matplotlib 绘图脚本（M6 官方示例之一）。
// 折线/柱状用常规 axes，雷达图用 polar；输出 figure.png（300dpi）。
func matplotlib(chart Chart) string {
	var b strings.Builder
	b.WriteString("import matplotlib.pyplot as plt\n")
	if chart.Type == "radar" {
		b.WriteString("import numpy as np\n")
	}
	b.WriteString("\nplt.rcParams['font.sans-serif'] = ['Microsoft YaHei', 'Noto Sans CJK SC', 'PingFang SC', 'DejaVu Sans']\n")
	b.WriteString("plt.rcParams['axes.unicode_minus'] = False\n\n")
	b.WriteString("labels = " + pyStringList(chart.Categories) + "\n")
	for i, s := range chart.Series {
		fmt.Fprintf(&b, "series_%d = %s\n", i, pyFloatList(s.Values))
	}
	b.WriteString("\n")
	if chart.Type == "radar" {
		b.WriteString("angles = np.linspace(0, 2 * np.pi, len(labels), endpoint=False).tolist()\n")
		b.WriteString("angles += angles[:1]\n")
		b.WriteString("fig, ax = plt.subplots(figsize=(6, 6), subplot_kw=dict(polar=True))\n")
		b.WriteString("ax.set_theta_offset(np.pi / 2)\nax.set_theta_direction(-1)\n")
		for i, s := range chart.Series {
			fmt.Fprintf(&b, "values = series_%d + series_%d[:1]\n", i, i)
			fmt.Fprintf(&b, "ax.plot(angles, values, label=%q)\n", s.Name)
			b.WriteString("ax.fill(angles, values, alpha=0.15)\n")
		}
		b.WriteString("ax.set_xticks(angles[:-1])\nax.set_xticklabels(labels)\n")
	} else {
		b.WriteString("fig, ax = plt.subplots(figsize=(8, 4.5))\n")
		b.WriteString("positions = list(range(len(labels)))\n")
		if chart.Type == "bar" {
			fmt.Fprintf(&b, "width = 0.8 / %d\n", len(chart.Series))
		}
		for i, s := range chart.Series {
			if chart.Type == "line" {
				fmt.Fprintf(&b, "ax.plot(positions, series_%d, marker='o', label=%q)\n", i, s.Name)
			} else {
				fmt.Fprintf(&b, "ax.bar([x + (%d - (%d - 1) / 2) * width for x in positions], series_%d, width, label=%q)\n", i, len(chart.Series), i, s.Name)
			}
		}
		b.WriteString("ax.set_xticks(positions, labels)\n")
	}
	low, high := axisBounds(chart)
	fmt.Fprintf(&b, "ax.set_ylim(%s, %s)\n", decimal(low), decimal(high))
	fmt.Fprintf(&b, "ax.set_ylabel(%q)\n", chart.YLabel)
	fmt.Fprintf(&b, "ax.set_title(%q)\n", chart.Title)
	b.WriteString("ax.legend()\nfig.tight_layout()\nfig.savefig('figure.png', dpi=300)\n")
	return b.String()
}

func pyStringList(xs []string) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = strconv.Quote(x)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func pyFloatList(xs []float64) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = strconv.FormatFloat(x, 'f', -1, 64)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
