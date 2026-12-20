package api

import (
	"context"
	"testing"

	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/XiaoleC05/CongoRAG/internal/domain"
	"github.com/XiaoleC05/CongoRAG/internal/knowledge"
	"github.com/XiaoleC05/CongoRAG/internal/platform"
)

func TestSelectCompareDocuments_RejectsInvalidSelection(t *testing.T) {
	ctx := context.Background()
	kbID, a, b, c, d, missing := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	docs := map[uuid.UUID]*knowledge.Document{
		a: {KnowledgeBaseID: kbID, Filename: "first.pdf", Status: knowledge.StatusReady},
		b: {KnowledgeBaseID: kbID, Filename: "second.pdf", Status: knowledge.StatusReady},
		c: {KnowledgeBaseID: uuid.New(), Status: knowledge.StatusReady},
		d: {KnowledgeBaseID: kbID, Status: knowledge.StatusProcessing},
	}
	getDoc := func(_ context.Context, id uuid.UUID) (*knowledge.Document, error) {
		doc, ok := docs[id]
		if !ok {
			return nil, platform.ErrNotFound
		}
		return doc, nil
	}
	for _, tc := range []struct {
		name string
		ids  []openapi_types.UUID
		topK int
	}{
		{"single", []uuid.UUID{a}, 8},
		{"too many", []uuid.UUID{a, b, c, d, missing}, 8},
		{"duplicated", []uuid.UUID{a, a}, 8},
		{"nil id", []uuid.UUID{a, uuid.Nil}, 8},
		{"outside library", []uuid.UUID{a, c}, 8},
		{"not ready", []uuid.UUID{a, d}, 8},
		{"missing", []uuid.UUID{a, missing}, 8},
		{"too little budget", []uuid.UUID{a, b, c}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := selectCompareDocuments(ctx, kbID, &tc.ids, tc.topK, getDoc)
			require.ErrorIs(t, err, platform.ErrInvalid)
		})
	}
	ids := []uuid.UUID{b, a}
	sources, err := selectCompareDocuments(ctx, kbID, &ids, 8, getDoc)
	require.NoError(t, err)
	require.Equal(t, []CompareSource{
		{DocumentId: b, Filename: "second.pdf"},
		{DocumentId: a, Filename: "first.pdf"},
	}, sources)
}

func TestCompareWithEvidence_WaitsForMultipleSources(t *testing.T) {
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	first := domain.Chunk{ID: uuid.New(), DocumentID: a, Filename: "a.pdf", PageStart: 3}
	second := domain.Chunk{ID: uuid.New(), DocumentID: b, Filename: "b.pdf", PageStart: 5}
	for _, tc := range []struct {
		name     string
		selected []CompareSource
		hits     []domain.Chunk
	}{
		{"empty", nil, nil},
		{"one document in whole-library search", nil, []domain.Chunk{first, first}},
		{"third selected source missing", []CompareSource{
			{DocumentId: a}, {DocumentId: b}, {DocumentId: c},
		}, []domain.Chunk{first, second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := compareWithEvidence(context.Background(), "问题", tc.selected, tc.hits,
				func(context.Context, string, string) (string, error) {
					t.Fatal("comparison should not call the model without the selected sources")
					return "", nil
				})
			require.NoError(t, err)
			require.NotNil(t, result.InsufficientEvidence)
			assert.True(t, *result.InsufficientEvidence)
			assert.NotNil(t, result.Citations)
			assert.Len(t, result.Citations, len(tc.hits))
			if len(tc.selected) > 0 {
				assert.Equal(t, 0, (*result.Sources)[2].Retrieved)
			}
		})
	}
}

func TestCompareWithEvidence_CountsUniqueValidReferencesAndKeepsAnchors(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	bbox := []float64{0.1, 0.2, 0.7, 0.3}
	chunks := []domain.Chunk{
		{ID: uuid.New(), DocumentID: a, Filename: "v1.pdf", PageStart: 5, BBox: bbox, Content: "第一段"},
		{ID: uuid.New(), DocumentID: b, Filename: "v7.md", Content: "第二段"},
		{ID: uuid.New(), DocumentID: a, Filename: "v1.pdf", PageStart: 7, Content: "第三段"},
	}
	result, err := compareWithEvidence(context.Background(), "版本有何变化？", nil, chunks,
		func(_ context.Context, system, user string) (string, error) {
			assert.Contains(t, system, "每份文献或版本单独一列")
			assert.Contains(t, user, "[1] （v1.pdf 第 5 页）第一段")
			assert.Contains(t, user, "[2] （v7.md）第二段")
			assert.Contains(t, user, "[3] （v1.pdf 第 7 页）第三段")
			return "方法见[1][1][3]，另一版本仅提到摘要[2]。", nil
		})
	require.NoError(t, err)
	assert.Nil(t, result.InsufficientEvidence)
	require.NotNil(t, result.Sources)
	assert.Equal(t, []CompareSource{
		{DocumentId: a, Filename: "v1.pdf", Retrieved: 2, Cited: 2},
		{DocumentId: b, Filename: "v7.md", Retrieved: 1, Cited: 1},
	}, *result.Sources)
	assert.Equal(t, 5, *result.Citations[0].Page)
	assert.Equal(t, bbox, *result.Citations[0].Bbox)
}

func TestCompareWithEvidence_BlocksUnverifiedModelTextAndKeepsEvidence(t *testing.T) {
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	chunks := []domain.Chunk{
		{DocumentID: a, Filename: "v1.pdf", PageStart: 5},
		{DocumentID: b, Filename: "v7.pdf", PageStart: 6},
		{DocumentID: c, Filename: "bert.pdf", PageStart: 7},
	}
	selected := []CompareSource{{DocumentId: a}, {DocumentId: b}, {DocumentId: c}}
	for _, tc := range []struct {
		name     string
		answer   string
		selected []CompareSource
		blocked  bool
	}{
		{"no references", "BERT 获得 BLEU 41.0", nil, true},
		{"one source", "仅法一[1]", nil, true},
		{"missing selected source", "法一[1]与法二[2]", selected, true},
		{"invalid reference", "法一[1]与法二[2]与法三[3]的分数[99999]", selected, true},
		{"two sources in whole library", "法一[1]与法二[2]", nil, false},
		{"every selected source", "法一[1]与法二[2]与法三[3]", selected, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := compareWithEvidence(context.Background(), "问题", tc.selected, chunks,
				func(context.Context, string, string) (string, error) { return tc.answer, nil })
			require.NoError(t, err)
			require.Len(t, result.Citations, len(chunks))
			require.Len(t, *result.Sources, len(chunks))
			if tc.blocked {
				require.NotNil(t, result.UnverifiedAnswer)
				assert.True(t, *result.UnverifiedAnswer)
				assert.NotContains(t, result.Answer, tc.answer)
			} else {
				assert.Nil(t, result.UnverifiedAnswer)
				assert.Equal(t, tc.answer, result.Answer)
			}
		})
	}
}
