# 部署收敛提案：三档可选栈

结论：pgvector 不可降级，sidecar 可以整个拿掉，外部模型必须保留但可以指向本机。三个方案都只做"可选化"，不动依赖与技术栈。最便宜的一处改动是 `deployments/production/docker-compose.yml:77-78`，把 sidecar 的等待条件从 `service_started` 改成 `service_healthy`。

## 一、真实依赖关系

### 1.1 绕不开 pgvector

| 位置 | 用途 | 拿掉之后 |
| --- | --- | --- |
| `migrations/0001_init.up.sql:14` | `CREATE EXTENSION IF NOT EXISTS vector` | 1 号迁移第一句失败，两套迁移都停在 0 |
| `migrations/0001_init.up.sql:66`、`:86` | `embedding halfvec` 两列 | `halfvec` 由扩展提供（同文件 `:10-11` 注释） |
| `internal/retrieval/postgres.go:239`、`:245` | ANN 主路径的 `<=>` | 检索 SQL 语法错误 |
| `internal/retrieval/postgres.go:282`、`:284` | 精确兜底路径的 `<=>` | 同上 |
| `internal/conversation/memory_postgres.go:109` | 长期记忆检索 | 会话记忆不工作 |
| `internal/llm/postgres.go:374-376` | `USING hnsw (embedding halfvec_cosine_ops)` | 建索引失败，检索退化成全表扫 |

官方 postgres 镜像不带这个扩展，启动包注释也写明了这一点（`deployments/startup/docker-compose.yml:21-23`）。拿掉 pgvector 的后果是整套服务起不来。检索质量下降那一档在这里不存在。

所以三个方案共用同一个数据库镜像 `pgvector/pgvector:0.8.6-pg18`，这一项没有可选空间。

### 1.2 绕不开 sidecar 的只有 PDF 一条通道

调用链只有一处：`internal/knowledge/usecase.go:713` 调 `u.pdfParser.ParsePDF`，端口声明在 `internal/knowledge/port.go:68`。

装配是两个根，都带开关：`apps/api/internal/app/app.go:168-170`、`apps/worker/internal/app/app.go:185-186`，条件都是 `cfg.PDFServiceURL != ""`。

没配时不是"能跑但慢"：`.pdf` 会在处理阶段落 failed 终态，错误串点名 `CONGORAG_PDF_SERVICE_URL`（`internal/knowledge/usecase.go:707-712`）。md/txt 走另一条分支（`:720-726`），完全不碰 sidecar。

页码、坐标、章节这三组字段是 0015 加的列（`migrations/0015_pdf_blocks.up.sql:16-25`）。没有 sidecar 时它们恒为 NULL 或默认值，阅读器大纲与按页跳转随之失效。

### 1.3 能降级的部分

| 能力 | 怎么降 | 代价 | 依据 |
| --- | --- | --- | --- |
| PDF 解析 | `CONGORAG_PDF_SERVICE_URL` 留空 | `.pdf` 落 failed，md/txt 不变 | `internal/platform/config.go:46-52` |
| worker 进程 | 不起 | 文档停在 queued，api 照常可用 | `Makefile:164-166`、`deployments/startup/docker-compose.yml:147-152` |
| OCR | sidecar 的 `/parse` 支持 `ocr=auto` / `on` / `off` | Go 侧没透传，当前不可调 | `sidecars/pdf-service/server.py:74` 对 `internal/pdfparse/pdfparse.go:102` |
| 外部模型 | 必须有一个 embedding 端点，指向本机 OpenAI 兼容服务即可 | 一个都没配时检索直接报错 | `internal/retrieval/usecase.go:359-368`、`:114-122` |

BYOK 这一项容易被误读成"可关"。它不可关：`Search` 第一件事就是解析当前 embedding 模型（`internal/retrieval/usecase.go:114`），没有就返回 `ErrNotFound`（`:366`）。能选的是端点在哪，不是要不要。

## 二、三个方案

### 方案 A 单机最小栈（进程直跑）

适用：本机开发与断网演示。

改动点：零代码改动。本机 PostgreSQL 需要装 pgvector 扩展，另需 golang-migrate 与 river 两个 CLI（`Makefile:11-14` 说明了它们由 `go install` 进 GOPATH/bin）。

启动：

```
docker compose -f deployments/docker/docker-compose.yml up -d --wait
make migrate-up
make river-migrate-up
make dev
make dev-worker
```

验证：

```
docker exec congorag-postgres psql -U postgres -d congorag -c "select extversion from pg_extension where extname='vector'"
curl -s http://127.0.0.1:3210/healthz
curl -s http://127.0.0.1:3210/readyz
curl -s -X POST http://127.0.0.1:3210/api/v1/visualize -H "Content-Type: application/json" -d '{"csv":"a,b\n1,2\n3,4","chartType":"auto","title":"t"}'
```

不可用：PDF 解析、页码与坐标、章节路径、OCR、阅读器按页跳转。上传 `.pdf` 应得到 failed 终态，错误文本含 `CONGORAG_PDF_SERVICE_URL`，这条本身就是降级生效的判据。

回滚：本方案只写业务数据，直接停进程即可。切回容器形态跑方案 B 的三条命令。

### 方案 B 无 sidecar 降级（现有启动包）

适用：评审机、只放 md/txt 的演示环境。

现状就长这样：`deployments/startup/docker-compose.yml` 的服务只有 postgres / migrate / api / worker（`:20`、`:70`、`:86`、`:153`），没有 pdf-service，也没有设 `CONGORAG_PDF_SERVICE_URL`。缺的只是一份写明"这样跑会少什么"的能力矩阵。

改动点：文档层面把能力边界写进 `deployments/startup/README.md`。代码零改动。

启动：

```
docker load -i images/congorag-images-linux-amd64.tar.gz
cp .env.example .env
docker compose up -d
```

验证：

```
docker compose ps
curl -s http://127.0.0.1:3210/readyz
```

上传一份 `.md` 应成功并完成索引，上传一份 `.pdf` 应 failed，`docker compose logs worker` 里能看到 `CONGORAG_PDF_SERVICE_URL`。

不可用：与方案 A 相同的四项。

回滚：`node scripts/rollback.mjs --dir deployments/startup --dry-run` 先看计划，再 `--yes`（`docs/upgrading.md:101-104`）。本方案不动 schema，回滚等价于切回方案 C。

### 方案 C 纯容器一键（含 sidecar）

适用：需要 PDF 页码能力的交付与评审演示。

改动点三处，都不涉及业务代码：

1. `deployments/production/docker-compose.yml:77-78` 与 `:95-96` 把 pdf-service 的等待条件从 `service_started` 改成 `service_healthy`。postgres 用的就是 `service_healthy`（`:45`），sidecar 镜像已经带 HEALTHCHECK（`sidecars/pdf-service/Dockerfile:27-28`，探 `/healthz`）。
2. 增加 `CONGORAG_PDF_OCR` 透传（依赖 `internal/pdfparse` 的补强第 4 条）。不做也能跑，做了才能在扫描件密集的库上关掉 OCR。
3. 三条 `docker build --target`（同文件 `:11-13` 注释）收敛成一个 Makefile target，减少手工步骤。

启动：

```
docker build --target api     -t congorag-api:v6 .
docker build --target worker  -t congorag-worker:v6 .
docker build --target migrate -t congorag-migrate:v6 .
cd deployments/production && cp .env.example .env
docker compose up -d --build
```

验证：

```
docker compose ps
curl -s http://127.0.0.1:8000/healthz
```

侧车自检返回 `status` / `version` / `ocr_available` 三个字段（`sidecars/pdf-service/server.py:51`）。上传一份 PDF 后，`curl -s http://127.0.0.1:3210/api/v1/documents/{id}/outline` 应返回非空目录，这是页码能力真的生效的判据。

不可用：无。前提是 BYOK 里 chat 与 embedding 两个模型都配好。

回滚：`docker compose stop pdf-service` 立刻退化成方案 B 的能力集；要连数据一起退，走 `node scripts/rollback.mjs --dir deployments/startup --yes`。

## 三、边界

这份提案只做可选化与降级，以下五件事不做：

1. 不把向量检索换成外部向量库（Qdrant、Milvus、pgvecto.rs）。驱动它的成本是重写 `internal/retrieval/postgres.go` 两个查询与检索融合层，收益为零。
2. 不把 sidecar 换成 Go 内嵌 PDF 库。双栏阅读顺序、扫描件 OCR、公式与表格结构都在 Python 生态里（`internal/pdfparse/pdfparse.go:4-7` 已写明这个取舍）。
3. 不把 PostgreSQL 换成 SQLite 或嵌入式库。两套迁移、River 队列表、`halfvec` 列都绑在 PG 上。
4. 不改 `CONGORAG_PDF_SERVICE_URL` 的语义。空字符串就是"关掉 PDF 通道"，这个约定写在 `internal/platform/config.go:48-51`，改动会让现有部署行为漂移。
5. 不引入新的编排层（K8s、Nomad）。三档 compose 加进程直跑已经覆盖开发、演示、交付三种场景。

## 四、对比与建议

| 方案 | 启动步骤 | 依赖组件 | 丢失的能力 |
| --- | --- | --- | --- |
| A 单机最小栈 | 5 | 3（postgres、api、worker） | PDF 解析、页码与坐标、章节路径、OCR、按页跳转 |
| B 无 sidecar 降级 | 3 | 4（多一个 migrate） | 同上 |
| C 纯容器一键 | 5 | 5（多一个 pdf-service） | 无，前提是 chat 与 embedding 两个模型都配好 |

步骤数口径：从零到 `:3210` 能问答所需的手工命令条数。组件数只算常驻进程与一次性迁移容器，不算宿主机工具链。

最值得先做的一条：改 `deployments/production/docker-compose.yml:77-78` 的等待条件。一行改动，消掉的是最难查的一类现场，也就是 api 显示 healthy、第一份 PDF 却撞上 sidecar 还在加载 RapidOCR 而落 failed。sidecar 镜像里已经有 HEALTHCHECK，postgres 也已经用 `service_healthy`，这里只是漏了同一份待遇。

另一条同样便宜的是方案 B 的文档化：能力矩阵写进启动包 README，评审机就不会在"为什么 PDF 传不上去"上耗时间。这一条不需要改一行代码。
