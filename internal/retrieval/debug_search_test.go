package retrieval

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/XiaoleC05/CongoRAG/internal/domain"
	"github.com/XiaoleC05/CongoRAG/internal/llm"
	"github.com/XiaoleC05/CongoRAG/internal/platform"
)

func TestSearchDebug_UsesKeywordIndexOnUpstreamError(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-unavailable", time.Now())
	registry := &fakeRegistry{embedderErr: platform.ErrUpstream}
	fake := newFakeRepo()
	fake.lexicalResult = []domain.Chunk{
		{ID: uuid.New(), DocumentID: uuid.New(), Filename: "attention.pdf",
			Content: "P100 GPUs", Score: 0.2, PageStart: 7, BBox: []float64{0.1, 0.2, 0.6, 0.3}},
	}
	u := NewUsecase(fake, registry, &fakeConfigRepo{models: []*llm.Model{model}}, nil)
	req := domain.SearchRequest{KnowledgeBaseID: uuid.New(), Text: "P100 GPUs", TopK: 2}

	chunks, mode, err := u.SearchDebug(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, SearchKeywordOnly, mode)
	require.Len(t, chunks, 1)
	assert.Equal(t, 7, chunks[0].PageStart)
	assert.Len(t, chunks[0].BBox, 4)
	assert.Positive(t, chunks[0].LexicalScore)
	assert.Zero(t, chunks[0].VectorScore)
	assert.Equal(t, 0, fake.lastSearchTopK)

	fake.lexicalResult = nil
	chunks, mode, err = u.SearchDebug(context.Background(), req)
	require.NoError(t, err)
	assert.Empty(t, chunks)
	assert.Equal(t, SearchKeywordOnly, mode)

	_, err = u.Search(context.Background(), req)
	require.ErrorIs(t, err, platform.ErrUpstream)

	fake.lexicalErr = errors.New("lexical path unavailable")
	_, _, err = u.SearchDebug(context.Background(), req)
	require.ErrorIs(t, err, platform.ErrUpstream)

	fake.lexicalErr = nil
	fake.lastLexicalQuery = ""
	req.Text = "..."
	_, _, err = u.SearchDebug(context.Background(), req)
	require.ErrorIs(t, err, platform.ErrUpstream)
	assert.Empty(t, fake.lastLexicalQuery)
}

func TestSearchDebug_DoesNotMaskMissingConfigurationOrCanceledRequest(t *testing.T) {
	fake := newFakeRepo()
	req := domain.SearchRequest{KnowledgeBaseID: uuid.New(), Text: "P100 GPUs"}
	registry := &fakeRegistry{embedderErr: platform.ErrUpstream}
	u := NewUsecase(fake, registry, &fakeConfigRepo{}, nil)
	_, _, err := u.SearchDebug(context.Background(), req)
	require.Error(t, err)
	assert.NotErrorIs(t, err, platform.ErrUpstream)
	assert.Empty(t, fake.lastLexicalQuery)

	model := embeddingModel(uuid.New(), "embed-unavailable", time.Now())
	u = NewUsecase(fake, registry, &fakeConfigRepo{models: []*llm.Model{model}}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = u.SearchDebug(ctx, req)
	require.Error(t, err)
	assert.Empty(t, fake.lastLexicalQuery)
}
