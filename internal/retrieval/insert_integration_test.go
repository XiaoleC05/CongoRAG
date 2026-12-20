// 连真实 PostgreSQL 的写入路径测试（issue #97）。
//
// 为什么要连真库：这条路径在 issue #97 里改了两处形状：写语句全部排到
// embedding 之后（拆分成了 EmbedChunks / ReplaceChunks 两半，单测能钉，
// 见 usecase_test.go 的 TestEmbedChunks_Fails_LeavesExistingChunksUntouched），
// 以及逐条 INSERT 换成一条语句多行。后者不能靠单测，一条语句里塞几百组
// 参数、几百个 halfvec，占位符编号对不对、pgvector 的编解码在 VALUES 列表
// 里是不是照样工作、参数上限有没有撞到，只有真的把它发给 PostgreSQL 才
// 知道。假 repo 复刻的是"我以为的" SQL。
//
// 用真库才看得见的第二件事：先删后插的重试安全性：这两个语句现在由
// 调用方（knowledge.ProcessDocument）放进同一个事务，但"先删后插"这个顺序
// 本身是 retrieval 的职责，所以这里仍然要显式验证"重跑一遍之后表里只有
// 新的一份"。测试直接调两半、用连接池当 q，事务边界不在这里测（那是
// knowledge 包的范围，见它 usecase_test.go 里那条事务位置的断言）。
//
// 门控：和别的集成测试一样走 internal/testdb：设了 CONGORAG_TEST_DB_URL
// 用它，没设就自己起容器（make test-integration），两个都没设就跳过。
package retrieval

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/XiaoleC05/CongoRAG/internal/domain"
	"github.com/XiaoleC05/CongoRAG/internal/llm"
	"github.com/XiaoleC05/CongoRAG/internal/testdb"
)

// requireTestDB 拿一个连上真库的池，并**把向量列设成本包假 embedder 的维度**。
//
// 为什么必须自己设，不能假设列的现状：internal/llm 的集成测试会把
// document_chunks.embedding ALTER 成 halfvec(768)，那个文件自己记着这条
// 全局副作用（"会动全局 schema，且这个副作用曾经真的咬过一次"）。而本包的
// cappedEmbedder 返回的是 1 维向量（见 usecase_test.go 的 Dim()）。
//
// 两个包共享同一个库时（CI 的 integration job 就是这样：一个容器跑
// `go test ./...`），谁先跑是不确定的；实测即便加了 -p 1 串行，llm 跑完
// 也**不会**把列恢复成无维度的 halfvec，于是这里插 1 维就会撞上
// "different halfvec dimensions 1 and 768"。本地 `make test-integration`
// 看不出来，那条路每个包起自己的容器，不存在这个共享。
//
// 所以：自己 ALTER 成 halfvec(1)，用完恢复成无维度的 halfvec，不把状态留给别人。
func requireTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := testdb.Require(t)

	ctx := context.Background()
	_, err := pool.Exec(ctx, `ALTER TABLE document_chunks ALTER COLUMN embedding TYPE halfvec(1)`)
	require.NoError(t, err, "把向量列设成假 embedder 的维度")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`ALTER TABLE document_chunks ALTER COLUMN embedding TYPE halfvec`)
	})

	return pool
}

// seedDocument 造一个知识库 + 一份文档，返回文档 id。
//
// document_chunks.document_id 是指向 documents 的外键，所以分块不能凭空插。
// 清理只删知识库：documents 和 document_chunks 由迁移里的 ON DELETE CASCADE
// 跟着走（0008 的注释点名过这条级联）。
func seedDocument(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	ctx := context.Background()

	kbID := uuid.New()
	docID := uuid.New()
	_, err := pool.Exec(ctx, `INSERT INTO knowledge_bases (id, name) VALUES ($1, $2)`, kbID, "insert-probe")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM knowledge_bases WHERE id = $1`, kbID)
	})

	_, err = pool.Exec(ctx,
		`INSERT INTO documents (id, knowledge_base_id, filename, storage_key, status)
		 VALUES ($1, $2, 'doc.md', $3, 'processing')`,
		docID, kbID, "insert-probe-"+uuid.NewString())
	require.NoError(t, err)
	return docID
}

func TestIntegration_SearchScopedToReadyDocumentInLibrary(t *testing.T) {
	pool := requireTestDB(t)
	ctx := context.Background()
	repo := NewPgRepo()
	first := seedDocument(t, pool)
	outside := seedDocument(t, pool)

	var kbID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT knowledge_base_id FROM documents WHERE id = $1`, first).Scan(&kbID))
	second := uuid.New()
	_, err := pool.Exec(ctx,
		`INSERT INTO documents (id, knowledge_base_id, filename, storage_key, status)
		 VALUES ($1, $2, 'second.md', $3, 'processing')`,
		second, kbID, "scope-probe-"+uuid.NewString())
	require.NoError(t, err)

	chunk := domain.Chunk{Content: "attention and reference data", PageStart: 7, PageEnd: 7}
	for _, id := range []uuid.UUID{first, second, outside} {
		require.NoError(t, repo.InsertChunks(ctx, pool, id, []domain.Chunk{chunk}, [][]float32{{1}}, "scope-probe"))
	}
	_, err = pool.Exec(ctx, `UPDATE documents SET status = 'ready' WHERE id IN ($1, $2)`, first, outside)
	require.NoError(t, err)
	for _, tc := range []struct {
		id   uuid.UUID
		want int
	}{
		{first, 1}, {second, 0}, {outside, 0},
	} {
		dense, err := repo.Search(ctx, pool, kbID, &tc.id, []float32{1}, "scope-probe", 4)
		require.NoError(t, err)
		sparse, err := repo.SearchLexical(ctx, pool, kbID, &tc.id, "attention", 4)
		require.NoError(t, err)
		require.Len(t, dense, tc.want)
		require.Len(t, sparse, tc.want)
		if tc.want > 0 {
			assert.Equal(t, tc.id, dense[0].DocumentID)
			assert.Equal(t, tc.id, sparse[0].DocumentID)
			assert.Equal(t, 7, sparse[0].PageStart)
		}
	}
}

// chunksOf 造 n 个内容各不相同的分块，内容里带着下标，插入顺序错位时
// 断言会直接指到是第几条。
func chunksOf(n int) []domain.Chunk {
	chunks := make([]domain.Chunk, n)
	for i := range chunks {
		chunks[i] = domain.Chunk{Content: "第 " + string(rune('a'+i%26)) + " 段#" + uuid.NewString()}
	}
	return chunks
}

func newIndexingUsecase(t *testing.T, pool *pgxpool.Pool) *Usecase {
	t.Helper()
	model := embeddingModel(uuid.New(), "embed-integration", time.Now())
	return NewUsecase(
		NewPgRepo(),
		&fakeRegistry{embedder: &cappedEmbedder{max: embedBatchSize}},
		&fakeConfigRepo{models: []*llm.Model{model}},
		pool,
	)
}

// 一份文档的分块数超过 insertRowsPerStmt 时，写入必须跨多条 INSERT 语句
// 完成，且一行都不能丢，多值 INSERT 的占位符编号是按行算出来的，
// 少拼一组、编号差一位，都会在这里以"行数对不上"或"内容错位"的形式炸出来。
func TestIntegration_EmbedThenReplace_SpansMultipleInsertStatements(t *testing.T) {
	pool := requireTestDB(t)
	ctx := context.Background()
	docID := seedDocument(t, pool)
	uc := newIndexingUsecase(t, pool)

	const n = insertRowsPerStmt + 7 // 故意跨过一条语句的上限
	chunks := chunksOf(n)

	require.NoError(t, embedAndReplace(t, uc, pool, docID, chunks))

	var rows, withVector int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*), count(embedding) FROM document_chunks WHERE document_id = $1`, docID,
	).Scan(&rows, &withVector))
	assert.Equal(t, n, rows, "跨语句写入不能丢行")
	assert.Equal(t, n, withVector, "每一条分块都要带上向量")

	var model string
	var distinctModels int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT min(embedding_model), count(DISTINCT embedding_model)
		 FROM document_chunks WHERE document_id = $1`, docID).Scan(&model, &distinctModels))
	assert.Equal(t, "embed-integration", model)
	assert.Equal(t, 1, distinctModels)
}

// 先删后插的重试安全性：River 会因为进程崩溃、网络抖动把同一个文档重投，
// 重投时整条索引路径会再跑一遍。跑完表里必须只剩新那一份，这条性质以前
// 靠"DELETE 和 INSERT 在同一个事务里、回滚兜住"，现在靠 ReplaceChunks
// 内部的顺序（先删后插）自己给。
func TestIntegration_EmbedThenReplace_RerunLeavesOnlyTheNewChunks(t *testing.T) {
	pool := requireTestDB(t)
	ctx := context.Background()
	docID := seedDocument(t, pool)
	uc := newIndexingUsecase(t, pool)

	require.NoError(t, embedAndReplace(t, uc, pool, docID, chunksOf(3)))
	// 第二次内容更少：旧分块必须被清掉，不是累加。
	require.NoError(t, embedAndReplace(t, uc, pool, docID, chunksOf(2)))

	var rows, withVector int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*), count(embedding) FROM document_chunks WHERE document_id = $1`, docID,
	).Scan(&rows, &withVector))
	assert.Equal(t, 2, rows, "重投之后表里只能有新那一份分块")
	assert.Equal(t, 2, withVector)
}

// 零分块（空文件、只剩空白的文件）也要清掉上一版的分块，否则检索还会
// 命中一段已经不存在的文本。这条同时覆盖了"零分块不发 embedding 请求"：
// 上面那两处断言过不去的话，说明 DELETE 被跳过了。
func TestIntegration_EmbedThenReplace_EmptyChunksClearsTheOldOnes(t *testing.T) {
	pool := requireTestDB(t)
	ctx := context.Background()
	docID := seedDocument(t, pool)
	uc := newIndexingUsecase(t, pool)

	require.NoError(t, embedAndReplace(t, uc, pool, docID, chunksOf(3)))
	require.NoError(t, embedAndReplace(t, uc, pool, docID, nil))

	var rows int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM document_chunks WHERE document_id = $1`, docID).Scan(&rows))
	assert.Equal(t, 0, rows)
}
