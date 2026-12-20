package visualize

import (
	"strings"
	"testing"
)

func TestBuildBarChart(t *testing.T) {
	csv := "方法,BLEU,参数量\nTransformer,28.4,65\nBERT,24.1,110\nGPT-3,0,175"
	res, err := Build(csv, "auto", "模型对比")
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if res.Chart.Type != "bar" {
		t.Fatalf("type = %s, want bar", res.Chart.Type)
	}
	if len(res.Chart.Categories) != 3 || res.Chart.Categories[0] != "Transformer" {
		t.Fatalf("categories = %v", res.Chart.Categories)
	}
	if len(res.Chart.Series) != 2 {
		t.Fatalf("series = %d, want 2", len(res.Chart.Series))
	}
	if strings.Count(res.Mermaid, "xychart-beta") != 1 || !strings.Contains(res.Mermaid, "bar \"BLEU\" [") ||
		!strings.Contains(res.Mermaid, "bar \"参数量\" [") {
		t.Fatalf("mermaid output = %q", res.Mermaid)
	}
	if !strings.Contains(res.TikZ, "\\begin{tikzpicture}") || !strings.Contains(res.TikZ, "\\addplot") {
		t.Fatalf("tikz output = %q", res.TikZ)
	}
	if !strings.Contains(res.Caption, "模型对比") {
		t.Fatalf("caption = %q", res.Caption)
	}
	if !strings.Contains(res.Matplotlib, "width = 0.8 / 2") ||
		!strings.Contains(res.Matplotlib, "(0 - (2 - 1) / 2) * width") ||
		!strings.Contains(res.Matplotlib, "(1 - (2 - 1) / 2) * width") {
		t.Fatalf("bar series are not grouped: %q", res.Matplotlib)
	}
}

func TestBuildLineChartNumericAxis(t *testing.T) {
	csv := "step,loss\n100,2.5\n200,1.8\n300,1.2"
	res, err := Build(csv, "auto", "训练损失")
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if res.Chart.Type != "line" {
		t.Fatalf("type = %s, want line", res.Chart.Type)
	}
	if len(res.Chart.Series) != 1 || len(res.Chart.Categories) != 3 || res.Chart.Categories[0] != "100" ||
		res.Chart.Categories[2] != "300" {
		t.Fatalf("step column should label the horizontal axis: %+v", res.Chart)
	}
	if !strings.Contains(res.Mermaid, "line \"loss\" [2.5, 1.8, 1.2]") {
		t.Fatalf("mermaid = %q", res.Mermaid)
	}
	if strings.Contains(res.TikZ, "ybar,") || !strings.Contains(res.TikZ, "sharp plot") ||
		!strings.Contains(res.TikZ, "(0,2.5) (1,1.8) (2,1.2)") {
		t.Fatalf("expected a line with the input data: %q", res.TikZ)
	}
}

func TestBuildSignedChartUsesSameBoundsAndEscapesLabels(t *testing.T) {
	input := "样本,差值\n\"A, (x)&_\",-0.0004\nB,0.0002"
	result, err := Build(input, "bar", "变化 %")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Mermaid, "-0.0004 --> 0.0002") ||
		!strings.Contains(result.TikZ, "ymin=-0.0004, ymax=0.0002") ||
		!strings.Contains(result.Matplotlib, "ax.set_ylim(-0.0004, 0.0002)") {
		t.Fatalf("signed small values were clipped: %+v", result)
	}
	if !strings.Contains(result.TikZ, `{A, (x)\&\_}`) ||
		!strings.Contains(result.TikZ, `title={变化 \%}`) ||
		!strings.Contains(result.TikZ, "(0,-0.0004) (1,0.0002)") {
		t.Fatalf("TikZ output = %q", result.TikZ)
	}
}

func TestBuildZeroChartUsesNonDegenerateBounds(t *testing.T) {
	result, err := Build("group,zero\na,0\nb,0", "line", "zero")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Mermaid, "0 --> 1") || !strings.Contains(result.TikZ, "ymin=0, ymax=1") ||
		!strings.Contains(result.Matplotlib, "ax.set_ylim(0, 1)") {
		t.Fatalf("zero chart bounds are degenerate: %+v", result)
	}
}

func TestBuildRadarKeepsRadarGeometryAndClosesSeries(t *testing.T) {
	result, err := Build("metric,A,B\nprecision,2,3\nrecall,3,2\nspeed,4,4", "radar", "metrics")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(result.Mermaid, "radar-beta") ||
		!strings.Contains(result.Mermaid, `curve s2["B"]{3, 2, 4}`) {
		t.Fatalf("Mermaid radar output = %q", result.Mermaid)
	}
	if !strings.Contains(result.TikZ, `\begin{polaraxis}`) ||
		!strings.Contains(result.TikZ, "(0,2) (120,3) (240,4) (360,2)") {
		t.Fatalf("TikZ radar output = %q", result.TikZ)
	}
	if !strings.Contains(result.Matplotlib, "subplot_kw=dict(polar=True)") ||
		!strings.Contains(result.Matplotlib, "series_1 + series_1[:1]") ||
		!strings.Contains(result.Matplotlib, "Noto Sans CJK SC") {
		t.Fatalf("Matplotlib radar output = %q", result.Matplotlib)
	}
}

func TestBuildNegativeRadarRequiresCartesianChart(t *testing.T) {
	_, err := Build("axis,value\na,-1\nb,1\nc,2", "radar", "signed")
	if err == nil || !strings.Contains(err.Error(), "半径不能表示负值") {
		t.Fatalf("expected an actionable negative-radar error, got %v", err)
	}
}

func TestBuildHeaderless(t *testing.T) {
	csv := "1,2\n3,4\n5,6"
	res, err := Build(csv, "", "")
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(res.Chart.Series) != 2 {
		t.Fatalf("series = %d, want 2", len(res.Chart.Series))
	}
	if res.Table.Headers[0] != "列1" {
		t.Fatalf("headers = %v", res.Table.Headers)
	}
}

func TestBuildNoNumeric(t *testing.T) {
	if _, err := Build("name,note\na,hello\nb,world", "", ""); err == nil {
		t.Fatal("expected error for CSV without numeric columns")
	}
}

func TestBuildEmpty(t *testing.T) {
	if _, err := Build("   ", "", ""); err == nil {
		t.Fatal("expected error for empty csv")
	}
}
