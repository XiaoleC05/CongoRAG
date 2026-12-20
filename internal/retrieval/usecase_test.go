package retrieval

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/XiaoleC05/CongoRAG/internal/domain"
	"github.com/XiaoleC05/CongoRAG/internal/llm"
	"github.com/XiaoleC05/CongoRAG/internal/platform"
)

// 假实现

var _ Repo = (*fakeRepo)(nil)

type fakeRepo struct {
	// chunks 按 docID 分组，模拟真实表里"一个文档对应若干行"的结构。
	chunks map[uuid.UUID][]domain.Chunk
	vecs   map[uuid.UUID][][]float32
	models map[uuid.UUID]string

	failInsert bool
	failDelete bool

	// Search 相关：既能摆放返回值，也能记录 Usecase.Search 传了什么参数。
	searchResult    []domain.Chunk
	searchErr       error
	lastSearchKBID  uuid.UUID
	lastSearchModel string
	lastSearchTopK  int
	lastSearchVec   []float32
	scopedVector    map[uuid.UUID][]domain.Chunk
	vectorDocIDs    []uuid.UUID

	// 混合检索第二路（词法）的摆放值与参数记录。
	lexicalResult    []domain.Chunk
	lexicalErr       error
	lastLexicalQuery string
	lastLexicalTopK  int
	scopedLexical    map[uuid.UUID][]domain.Chunk
	lexicalDocIDs    []uuid.UUID
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{
		chunks: map[uuid.UUID][]domain.Chunk{},
		vecs:   map[uuid.UUID][][]float32{},
		models: map[uuid.UUID]string{},
	}
}

func (f *fakeRepo) InsertChunks(ctx context.Context, q platform.Querier, docID uuid.UUID, chunks []domain.Chunk, vecs [][]float32, model string) error {
	if f.failInsert {
		return errors.New("fake insert failure")
	}
	f.chunks[docID] = chunks
	f.vecs[docID] = vecs
	f.models[docID] = model
	return nil
}

func (f *fakeRepo) DeleteByDocument(ctx context.Context, q platform.Querier, docID uuid.UUID) error {
	if f.failDelete {
		return errors.New("fake delete failure")
	}
	delete(f.chunks, docID)
	delete(f.vecs, docID)
	delete(f.models, docID)
	return nil
}

// searchResult 让测试直接摆放"这次 Search 该返回什么"，不需要真的模拟
// pgvector 的余弦距离计算，那部分只有连真实 Postgres 才测得出意义
// （见 llm 包 postgres_integration_test.go 同样的取舍）。
func (f *fakeRepo) Search(ctx context.Context, q platform.Querier, kbID uuid.UUID, docID *uuid.UUID, vec []float32, model string, topK int) ([]domain.Chunk, error) {
	f.lastSearchKBID = kbID
	f.lastSearchModel = model
	f.lastSearchTopK = topK
	f.lastSearchVec = vec
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	if docID != nil {
		f.vectorDocIDs = append(f.vectorDocIDs, *docID)
		return f.scopedVector[*docID], nil
	}
	return f.searchResult, nil
}

func (f *fakeRepo) SearchLexical(ctx context.Context, q platform.Querier, kbID uuid.UUID, docID *uuid.UUID, tsQuery string, topK int) ([]domain.Chunk, error) {
	f.lastLexicalQuery = tsQuery
	f.lastLexicalTopK = topK
	if f.lexicalErr != nil {
		return nil, f.lexicalErr
	}
	if docID != nil {
		f.lexicalDocIDs = append(f.lexicalDocIDs, *docID)
		return f.scopedLexical[*docID], nil
	}
	return f.lexicalResult, nil
}

func TestSearchDocuments_BalancesSourcesAndEmbedsOnce(t *testing.T) {
	kb, a, b, empty := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	sharedText := "Both editions discuss attention efficiency and hardware."
	a1 := domain.Chunk{ID: uuid.New(), DocumentID: a, Content: sharedText}
	a2 := domain.Chunk{ID: uuid.New(), DocumentID: a, Content: "The first version describes the optimizer."}
	b1 := domain.Chunk{ID: uuid.New(), DocumentID: b, Content: sharedText}
	b2 := domain.Chunk{ID: uuid.New(), DocumentID: b, Content: "The revision includes a reproduction note."}
	fake := newFakeRepo()
	fake.scopedVector = map[uuid.UUID][]domain.Chunk{a: {a1, a2}, b: {b1}}
	fake.scopedLexical = map[uuid.UUID][]domain.Chunk{a: {a1}, b: {b1, b2}}
	registry := &fakeRegistry{embedder: &fakeEmbedder{dim: 1}}
	model := embeddingModel(uuid.New(), "embed-scope", time.Now())
	usecase := NewUsecase(fake, registry, &fakeConfigRepo{models: []*llm.Model{model}}, nil)

	docIDs := []uuid.UUID{a, b, empty}
	chunks, err := usecase.SearchDocuments(context.Background(), domain.SearchRequest{
		KnowledgeBaseID: kb, Text: "attention", TopK: 5,
	}, docIDs)
	require.NoError(t, err)
	require.Len(t, chunks, 4)
	assert.Equal(t, []uuid.UUID{a1.ID, b1.ID, a2.ID, b2.ID},
		[]uuid.UUID{chunks[0].ID, chunks[1].ID, chunks[2].ID, chunks[3].ID})
	assert.Equal(t, docIDs, fake.vectorDocIDs)
	assert.Equal(t, docIDs, fake.lexicalDocIDs)
	assert.Equal(t, kb, fake.lastSearchKBID)
	assert.Equal(t, 1, registry.embedderCalls)
	assert.NotEmpty(t, fake.lastLexicalQuery)
}

// fakeRegistry 只实现 EmbedChunks 真正用到的 Embedder；其余方法
// 用不到，返回错误而不是零值，用到了就会在测试里立刻炸出来。
var _ llm.Registry = (*fakeRegistry)(nil)

type fakeRegistry struct {
	embedder llm.Embedder
	// lastModelID 记录最近一次 Embedder() 调用传的 modelID，
	// 用来断言"确实用了 activeEmbeddingModel 解析出的那个 ID"。
	lastModelID string
	embedderErr error

	embedderCalls int
}

func (f *fakeRegistry) embedderCalled() bool { return f.embedderCalls > 0 }

func (f *fakeRegistry) Chat(ctx context.Context, modelID string) (llm.ChatModel, error) {
	return nil, errors.New("fakeRegistry.Chat: not implemented, this test should not reach here")
}

func (f *fakeRegistry) Embedder(ctx context.Context, modelID string) (llm.Embedder, error) {
	f.embedderCalls++
	f.lastModelID = modelID
	if f.embedderErr != nil {
		return nil, f.embedderErr
	}
	return f.embedder, nil
}

func (f *fakeRegistry) Tokenizer(ctx context.Context, modelID string) (llm.Tokenizer, error) {
	return nil, errors.New("fakeRegistry.Tokenizer: not implemented, this test should not reach here")
}

func (f *fakeRegistry) ActiveModelID(ctx context.Context, kind llm.Kind) (string, error) {
	return "", errors.New("fakeRegistry.ActiveModelID: not implemented, this test should not reach here")
}

func (f *fakeRegistry) ActiveModel(ctx context.Context, kind llm.Kind) (*llm.Model, error) {
	return nil, errors.New("fakeRegistry.ActiveModel: not implemented, this test should not reach here")
}

// RecordUsage 记账（issue #47）。这些测试不关心用量，空实现即可。
func (f *fakeRegistry) RecordUsage(ctx context.Context, modelID string, kind llm.Kind, u llm.Usage) {
}

func (f *fakeRegistry) Capabilities(ctx context.Context, modelID string) (llm.Capabilities, error) {
	return llm.Capabilities{}, errors.New("fakeRegistry.Capabilities: not implemented, this test should not reach here")
}

func (f *fakeRegistry) ProbeEmbeddingDimension(ctx context.Context, baseURL, apiKey, modelID string) (int, error) {
	return 0, errors.New("fakeRegistry.ProbeEmbeddingDimension: not implemented, this test should not reach here")
}

func (f *fakeRegistry) ResolveChatEndpoint(ctx context.Context, modelID string) (string, string, string, error) {
	return "", "", "", errors.New("fakeRegistry.ResolveChatEndpoint: not implemented, this test should not reach here")
}

// fakeEmbedder 返回确定性的向量（每个文本一个长度为 1 的向量，值是文本长度），
// 不需要真的算语义，这一层测的是"embed 完之后有没有正确落库"，
// 不是"embedding 算得准不准"。
type fakeEmbedder struct {
	dim       int
	failEmbed bool
	mismatch  bool // 故意返回和输入数量不一致的向量，测防御性检查
}

func (e *fakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if e.failEmbed {
		return nil, errors.New("fake embed failure")
	}
	n := len(texts)
	if e.mismatch {
		n++
	}
	out := make([][]float32, n)
	for i := range out {
		out[i] = []float32{float32(i)}
	}
	return out, nil
}

func (e *fakeEmbedder) Dim() int { return e.dim }

var _ llm.ConfigRepo = (*fakeConfigRepo)(nil)

// fakeConfigRepo 只需要 ListModels，activeEmbeddingModel 只调这一个方法。
type fakeConfigRepo struct {
	models  []*llm.Model
	failErr error
}

func (f *fakeConfigRepo) UpdateModel(ctx context.Context, q platform.Querier, m *llm.Model) error {
	for i, existing := range f.models {
		if existing.ID == m.ID {
			f.models[i] = m
			return nil
		}
	}
	return fmt.Errorf("model %s: %w", m.ID, platform.ErrNotFound)
}
func (f *fakeConfigRepo) DeleteModel(ctx context.Context, q platform.Querier, id uuid.UUID) error {
	for i, existing := range f.models {
		if existing.ID == id {
			f.models = append(f.models[:i], f.models[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("model %s: %w", id, platform.ErrNotFound)
}

func (f *fakeConfigRepo) UpsertProvider(ctx context.Context, q platform.Querier, p *llm.Provider, keyCiphertext []byte) error {
	return errors.New("not implemented")
}
func (f *fakeConfigRepo) ListProviders(ctx context.Context, q platform.Querier) ([]*llm.Provider, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeConfigRepo) GetProvider(ctx context.Context, q platform.Querier, id uuid.UUID) (*llm.Provider, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeConfigRepo) GetProviderKey(ctx context.Context, q platform.Querier, id uuid.UUID) ([]byte, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeConfigRepo) UpsertModel(ctx context.Context, q platform.Querier, m *llm.Model) error {
	return errors.New("not implemented")
}
func (f *fakeConfigRepo) ListModels(ctx context.Context, q platform.Querier) ([]*llm.Model, error) {
	if f.failErr != nil {
		return nil, f.failErr
	}
	return f.models, nil
}
func (f *fakeConfigRepo) GetModel(ctx context.Context, q platform.Querier, id uuid.UUID) (*llm.Model, error) {
	for _, m := range f.models {
		if m.ID == id {
			return m, nil
		}
	}
	return nil, platform.ErrNotFound
}

func embeddingModel(id uuid.UUID, modelID string, createdAt time.Time) *llm.Model {
	return &llm.Model{ID: id, ModelID: modelID, Kind: llm.KindEmbedding, CreatedAt: createdAt}
}

func chatModel(id uuid.UUID, createdAt time.Time) *llm.Model {
	return &llm.Model{ID: id, ModelID: "gpt-x", Kind: llm.KindChat, CreatedAt: createdAt}
}

// embedAndReplace 复刻 knowledge.ProcessDocument 的调用顺序：先 EmbedChunks
// 再 ReplaceChunks（生产代码里这两步中间夹着一个事务，这里不测事务本身，
// 那是 knowledge 包的测试范围）。
//
// 为什么要这个辅助函数：issue #97 把 IndexDocument 拆成两半之后，
// "整条索引路径跑通"这件事要写两行才看得到；用例里关心的是拆分后的整体
// 行为（落库内容、分批、幂等），不是某一半，所以合成一处。
//
// q 同时喂给两半：单测传 nil（假 repo 不看它），集成测试传真连接池。
// 生产代码里两半拿到的 q 不同（连接池 vs 事务），但连接池对两者都合法。
func embedAndReplace(t *testing.T, uc *Usecase, q platform.Querier, docID uuid.UUID, chunks []domain.Chunk) error {
	t.Helper()
	vecs, model, err := uc.EmbedChunks(context.Background(), q, docID, chunks)
	if err != nil {
		return err
	}
	return uc.ReplaceChunks(context.Background(), q, docID, chunks, vecs, model)
}

// ════════════════════════════════════════════════════════════════
// activeEmbeddingModel（通过 EmbedChunks 间接测，它是私有方法）
// ════════════════════════════════════════════════════════════════

func TestEmbedChunks_UsesLatestEmbeddingModel(t *testing.T) {
	older := embeddingModel(uuid.New(), "old-embed", time.Now().Add(-time.Hour))
	newer := embeddingModel(uuid.New(), "new-embed", time.Now())
	ignoredChat := chatModel(uuid.New(), time.Now().Add(time.Hour)) // 时间更新但 kind 不对，必须被忽略

	repo := newFakeRepo()
	embedder := &fakeEmbedder{}
	registry := &fakeRegistry{embedder: embedder}
	configRepo := &fakeConfigRepo{models: []*llm.Model{older, newer, ignoredChat}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	chunks := []domain.Chunk{{Content: "a"}, {Content: "b"}}
	_, model, err := uc.EmbedChunks(context.Background(), nil, uuid.New(), chunks)

	require.NoError(t, err)
	assert.Equal(t, newer.ID.String(), registry.lastModelID, "必须选最近创建的那个 embedding 模型，且不能被更晚创建的 chat 模型抢走")
	assert.Equal(t, newer.ModelID, model, "返回的模型名是落库要写进 embedding_model 的那一个")
}

func TestEmbedChunks_NoEmbeddingModelConfigured(t *testing.T) {
	repo := newFakeRepo()
	registry := &fakeRegistry{embedder: &fakeEmbedder{}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{chatModel(uuid.New(), time.Now())}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	_, _, err := uc.EmbedChunks(context.Background(), nil, uuid.New(), []domain.Chunk{{Content: "a"}})

	assert.ErrorIs(t, err, platform.ErrNotFound)
}

// ════════════════════════════════════════════════════════════════
// EmbedChunks + ReplaceChunks，先删后插的幂等性 + 落库内容
// ════════════════════════════════════════════════════════════════

func TestEmbedThenReplace_Success(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	registry := &fakeRegistry{embedder: &fakeEmbedder{}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	docID := uuid.New()
	chunks := []domain.Chunk{{Content: "第一段"}, {Content: "第二段"}}

	err := embedAndReplace(t, uc, nil, docID, chunks)

	require.NoError(t, err)
	assert.Equal(t, chunks, repo.chunks[docID])
	assert.Equal(t, model.ModelID, repo.models[docID], "落库的应该是人类可读的 ModelID，不是内部的 uuid")
	require.Len(t, repo.vecs[docID], 2)
}

// 先删后插是重试安全性的核心：不先清空的话，同一个文档被 worker
// 重新处理一次（River 重试），表里会堆积两份重复的分块。
func TestReplaceChunks_ClearsExistingChunksFirst(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	registry := &fakeRegistry{embedder: &fakeEmbedder{}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	docID := uuid.New()
	// 模拟"上一次已经写过一份旧数据"。
	repo.chunks[docID] = []domain.Chunk{{Content: "旧的、应该被清掉的分块"}}

	chunks := []domain.Chunk{{Content: "新分块"}}
	vecs := [][]float32{{0.1}}
	err := uc.ReplaceChunks(context.Background(), nil, docID, chunks, vecs, model.ModelID)

	require.NoError(t, err)
	require.Len(t, repo.chunks[docID], 1, "重新索引之后应该只有新的那一份，不是新旧累加")
	assert.Equal(t, "新分块", repo.chunks[docID][0].Content)
}

func TestReplaceChunks_EmptyChunks_StillClearsOldOnes(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	registry := &fakeRegistry{embedder: &fakeEmbedder{}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	docID := uuid.New()
	repo.chunks[docID] = []domain.Chunk{{Content: "旧的"}}

	err := uc.ReplaceChunks(context.Background(), nil, docID, nil, nil, "")

	require.NoError(t, err)
	assert.NotContains(t, repo.chunks, docID, "空文档（比如一个空文件）应该清空旧分块，不该保留")
	assert.False(t, registry.embedderCalled(), "零个分块不该发一次空的 embedding 请求")
}

// 这条钉的是 issue #97 的写顺序：写语句只允许出现在全部 embedding
// 返回之后：embedding 是对上游的 HTTP 调用，调用方（knowledge.ProcessDocument）
// 曾经把整条索引路径包在写事务里，那段往返的每一秒都占着连接池的一个
// 连接。拆分之后这一半只发网络请求、不碰库（除了那次 ListModels 读），
// 于是"上游失败时旧分块一条都没被动过"成了可断言的性质，以前这条性质
// 是靠事务回滚给的，现在靠"写只在另一半里"给。
func TestEmbedChunks_Fails_LeavesExistingChunksUntouched(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	registry := &fakeRegistry{embedder: &fakeEmbedder{failEmbed: true}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	docID := uuid.New()
	repo.chunks[docID] = []domain.Chunk{{Content: "上一次成功索引的分块"}}
	repo.models[docID] = model.ModelID

	_, _, err := uc.EmbedChunks(context.Background(), nil, docID, []domain.Chunk{{Content: "a"}})

	require.Error(t, err)
	require.Contains(t, repo.chunks, docID, "embedding 失败时不该先删掉旧分块，文档还要靠它们被检索到")
	assert.Equal(t, "上一次成功索引的分块", repo.chunks[docID][0].Content)
}

func TestEmbedChunks_Fails(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	registry := &fakeRegistry{embedder: &fakeEmbedder{failEmbed: true}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	_, _, err := uc.EmbedChunks(context.Background(), nil, uuid.New(), []domain.Chunk{{Content: "a"}})

	require.Error(t, err)
}

// 分批：provider 对单次请求的 input 条数有上限

// cappedEmbedder 模拟"单次请求最多收 max 条 input"，超了就报错，
// OpenAI 的 /v1/embeddings 就是这样（input 数组上限 2048），而 eino 的
// embedder 是直通，调用方给多少条它一次发多少条。
//
// 它同时校验向量与文本的对应关系：向量值取文本长度，所以拼回来之后
// 只要有一条错位，断言就会看到长度对不上。
type cappedEmbedder struct {
	max   int
	calls []int // 每次请求的条数，用来断言确实分批了
}

func (e *cappedEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) > e.max {
		return nil, errors.New("too many inputs in one embedding request")
	}
	e.calls = append(e.calls, len(texts))
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = []float32{float32(len([]rune(text)))}
	}
	return out, nil
}

func (e *cappedEmbedder) Dim() int { return 1 }

// 这条是#16的回归测试：以前整条索引路径把整篇文档的所有分块塞进一次
// embedder.Embed，一份切出几千块的文档必然 400：事务回滚、文档标 failed，
// 重传还是同样的块数、同样失败，用户手上没有任何可调的杠杆。
func TestEmbedChunks_LargeDocument_IsBatched(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	// 上限故意设得远小于分块数，确保不分批就一定失败。
	embedder := &cappedEmbedder{max: embedBatchSize}
	registry := &fakeRegistry{embedder: embedder}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	docID := uuid.New()
	// 长度逐个递增，向量值 = 文本长度就成了"这条向量属于哪个分块"的指纹。
	const n = embedBatchSize*2 + 7
	chunks := make([]domain.Chunk, n)
	for i := range chunks {
		chunks[i] = domain.Chunk{Content: strings.Repeat("x", i+1)}
	}

	err := embedAndReplace(t, uc, nil, docID, chunks)

	require.NoError(t, err, "分块数超过单次请求上限时应该自动分批，而不是把错误抛给上游")
	require.Len(t, embedder.calls, 3, "3 批：256 + 256 + 7")
	for i, got := range embedder.calls {
		assert.LessOrEqual(t, got, embedBatchSize, "第 %d 批超过了单次请求上限", i+1)
	}

	// 拼回来的向量必须和 chunks 一一对应、顺序不变。
	require.Len(t, repo.vecs[docID], n)
	for i, vec := range repo.vecs[docID] {
		require.Len(t, vec, 1)
		assert.Equal(t, float32(len([]rune(chunks[i].Content))), vec[0],
			"第 %d 个分块的向量错位了", i)
	}
	assert.Equal(t, chunks, repo.chunks[docID])
}

// 分批不能改变"上游返回条数不对就报错"这条防线，每一批都要查。
func TestEmbedChunks_BatchedMismatchStillFails(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	registry := &fakeRegistry{embedder: &fakeEmbedder{mismatch: true}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	chunks := make([]domain.Chunk, embedBatchSize+1)
	for i := range chunks {
		chunks[i] = domain.Chunk{Content: "x"}
	}

	_, _, err := uc.EmbedChunks(context.Background(), nil, uuid.New(), chunks)

	assert.ErrorIs(t, err, platform.ErrUpstream)
}

// embedder 返回的向量数量和送进去的文本数量不一致，必须显式报错，
// 不能假装对齐、把某一段的向量错配给另一段。
func TestEmbedChunks_EmbedderReturnsMismatchedCount(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	registry := &fakeRegistry{embedder: &fakeEmbedder{mismatch: true}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	_, _, err := uc.EmbedChunks(context.Background(), nil, uuid.New(), []domain.Chunk{{Content: "a"}, {Content: "b"}})

	assert.ErrorIs(t, err, platform.ErrUpstream)
}

func TestReplaceChunks_InsertFails(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	repo.failInsert = true
	registry := &fakeRegistry{embedder: &fakeEmbedder{}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	err := uc.ReplaceChunks(context.Background(), nil, uuid.New(),
		[]domain.Chunk{{Content: "a"}}, [][]float32{{0.1}}, model.ModelID)

	require.Error(t, err)
}

// ════════════════════════════════════════════════════════════════
// DeleteByDocument
// ════════════════════════════════════════════════════════════════

func TestDeleteByDocument_Success(t *testing.T) {
	repo := newFakeRepo()
	uc := NewUsecase(repo, &fakeRegistry{}, &fakeConfigRepo{}, nil)

	docID := uuid.New()
	repo.chunks[docID] = []domain.Chunk{{Content: "a"}}

	err := uc.DeleteByDocument(context.Background(), nil, docID)

	require.NoError(t, err)
	assert.NotContains(t, repo.chunks, docID)
}

func TestDeleteByDocument_PropagatesError(t *testing.T) {
	repo := newFakeRepo()
	repo.failDelete = true
	uc := NewUsecase(repo, &fakeRegistry{}, &fakeConfigRepo{}, nil)

	err := uc.DeleteByDocument(context.Background(), nil, uuid.New())

	require.Error(t, err)
}

// ════════════════════════════════════════════════════════════════
// Search，conversation.ChunkSearcher 的实现
// ════════════════════════════════════════════════════════════════

func TestSearch_Success(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	chunkID := uuid.New()
	repo.searchResult = []domain.Chunk{{
		ID: chunkID, Content: "命中的分块", Score: 0.87, Filename: "a.md",
		PageStart: 7, BBox: []float64{0.1, 0.2, 0.3, 0.4},
	}}
	registry := &fakeRegistry{embedder: &fakeEmbedder{}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	kbID := uuid.New()
	got, err := uc.Search(context.Background(), domain.SearchRequest{
		KnowledgeBaseID: kbID, Text: "查询文本", TopK: 3,
	})

	require.NoError(t, err)
	require.Len(t, got, 1, "没有词法结果时，融合结果就是向量那一路")
	assert.Equal(t, chunkID, got[0].ID)
	assert.Equal(t, 7, got[0].PageStart, "学术定位字段必须原样带出")
	// 融合后 Score 是 RRF 分（不是余弦），两路原始分留在专门字段里。
	assert.Greater(t, got[0].Score, 0.0)
	assert.InDelta(t, 0.87, got[0].VectorScore, 1e-9)
	assert.Zero(t, got[0].LexicalScore)

	// Repo.Search 收到的参数：KB、解析出的 embedding 模型、放大的召回数。
	assert.Equal(t, kbID, repo.lastSearchKBID)
	assert.Equal(t, model.ModelID, repo.lastSearchModel)
	assert.Equal(t, 20, repo.lastSearchTopK, "topK=3 时按 4 倍放大并抬到下限 20")
	assert.NotEmpty(t, repo.lastSearchVec, "应该真的调用了 embedder 把查询文本变成向量")
	// 词法这一路用同一套切词规则拼 tsquery。
	assert.Contains(t, repo.lastLexicalQuery, "查询")
	assert.Equal(t, 20, repo.lastLexicalTopK)
}

func TestSearch_HybridFusesVectorAndLexical(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()

	sharedID := uuid.New()
	lexicalOnlyID := uuid.New()
	repo.searchResult = []domain.Chunk{{ID: sharedID, Content: "向量命中", Score: 0.9, Filename: "a.md"}}
	repo.lexicalResult = []domain.Chunk{
		{ID: lexicalOnlyID, Content: "词法命中", Score: 4.2, Filename: "b.md", PageStart: 3},
		{ID: sharedID, Content: "向量命中", Score: 1.1, Filename: "a.md"},
	}
	registry := &fakeRegistry{embedder: &fakeEmbedder{}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	got, err := uc.Search(context.Background(), domain.SearchRequest{
		KnowledgeBaseID: uuid.New(), Text: "查询文本", TopK: 5,
	})
	require.NoError(t, err)
	require.Len(t, got, 2, "两路并集必须都在")

	// 两路都命中的那块排第一：RRF 分数是两次排名贡献之和。
	assert.Equal(t, sharedID, got[0].ID)
	assert.InDelta(t, 0.9, got[0].VectorScore, 1e-9)
	assert.InDelta(t, 1.1, got[0].LexicalScore, 1e-9)
	assert.Equal(t, lexicalOnlyID, got[1].ID)
	assert.Zero(t, got[1].VectorScore)
	assert.InDelta(t, 4.2, got[1].LexicalScore, 1e-9)
	assert.Greater(t, got[0].Score, got[1].Score)
}

func TestSearch_LexicalFailureFallsBackToVector(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	chunkID := uuid.New()
	repo.searchResult = []domain.Chunk{{ID: chunkID, Content: "向量命中", Score: 0.8, Filename: "a.md"}}
	repo.lexicalErr = errors.New("tsquery syntax error")
	registry := &fakeRegistry{embedder: &fakeEmbedder{}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	got, err := uc.Search(context.Background(), domain.SearchRequest{
		KnowledgeBaseID: uuid.New(), Text: "查询文本", TopK: 5,
	})
	require.NoError(t, err, "词法失败不应让整个检索失败")
	require.Len(t, got, 1)
	assert.Equal(t, chunkID, got[0].ID)
}

// TopK <= 0（调用方没指定）时应该退回 Usecase 的默认值，
// 不能把 0 原样传给 Repo.Search，LIMIT 0 会让查询直接返回空结果。
func TestSearch_DefaultsTopKWhenNotSpecified(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	registry := &fakeRegistry{embedder: &fakeEmbedder{}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	_, err := uc.Search(context.Background(), domain.SearchRequest{
		KnowledgeBaseID: uuid.New(), Text: "查询文本", TopK: 0,
	})

	require.NoError(t, err)
	assert.Equal(t, 20, repo.lastSearchTopK, "默认 topK=5 时召回放大到下限 20")
}

// WithTopK 这个 Functional Option 设的默认值应该被用上，
// 而不是包级常量 defaultTopK。
func TestSearch_WithTopKOption_OverridesDefault(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	registry := &fakeRegistry{embedder: &fakeEmbedder{}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil, WithTopK(20))

	_, err := uc.Search(context.Background(), domain.SearchRequest{
		KnowledgeBaseID: uuid.New(), Text: "查询文本",
	})

	require.NoError(t, err)
	assert.Equal(t, 50, repo.lastSearchTopK, "WithTopK(20) 时 4 倍召回被上限 50 截住")
}

func TestSearch_NoEmbeddingModelConfigured(t *testing.T) {
	repo := newFakeRepo()
	registry := &fakeRegistry{embedder: &fakeEmbedder{}}
	configRepo := &fakeConfigRepo{} // 空的，没有任何模型
	uc := NewUsecase(repo, registry, configRepo, nil)

	_, err := uc.Search(context.Background(), domain.SearchRequest{
		KnowledgeBaseID: uuid.New(), Text: "查询文本",
	})

	assert.ErrorIs(t, err, platform.ErrNotFound)
}

func TestSearch_EmbedFails(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	registry := &fakeRegistry{embedder: &fakeEmbedder{failEmbed: true}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	_, err := uc.Search(context.Background(), domain.SearchRequest{
		KnowledgeBaseID: uuid.New(), Text: "查询文本",
	})

	require.Error(t, err)
}

func TestSearch_RepoFails(t *testing.T) {
	model := embeddingModel(uuid.New(), "embed-1", time.Now())
	repo := newFakeRepo()
	repo.searchErr = errors.New("db boom")
	registry := &fakeRegistry{embedder: &fakeEmbedder{}}
	configRepo := &fakeConfigRepo{models: []*llm.Model{model}}
	uc := NewUsecase(repo, registry, configRepo, nil)

	_, err := uc.Search(context.Background(), domain.SearchRequest{
		KnowledgeBaseID: uuid.New(), Text: "查询文本",
	})

	require.Error(t, err)
}
