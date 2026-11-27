# 四个"薄壳"模块的深度评审

结论：三个该补强，一个建议合并。最贵的地方不在行数：`internal/arxiv` 的 `DownloadPDF` 覆盖 0.0%，`internal/visualize` 的 TikZ 生成器恒输出柱状图（`internal/visualize/visualize.go:275`）。

## 口径

行数用非空行统计（`Get-Content | Where-Object { $_.Trim() -ne '' }`），与任务给的 268 / 347 / 475 / 293 一致。覆盖率命令：

```
go test -count=1 -cover ./internal/arxiv ./internal/recommend ./internal/visualize ./internal/pdfparse
```

实测 56.0% / 75.9% / 84.4% / 86.2%，合计 78.1%（`go tool cover -func` 逐函数值见后文各节）。

## 汇总

| 模块 | 非空行 | 单测覆盖 | 对外暴露 | 调用方数 | 判定 |
| --- | --- | --- | --- | --- | --- |
| internal/arxiv | 268 | 56.0% | 1 个 client + 1 个值类型 | 2 | 补强 |
| internal/recommend | 347 | 75.9% | 2 个纯函数 + 1 个 Store | 1 | 收敛 |
| internal/visualize | 475 | 84.4% | 1 个 Build + 4 个 DTO | 1 | 补强 |
| internal/pdfparse | 293 | 86.2% | 1 个 client（实现端口） | 3 | 补强 |

## 一、internal/arxiv（268 行）

### 暴露面（6 个符号）

- 常量 `DefaultBaseURL`，`internal/arxiv/arxiv.go:27`。
- 结构 `Paper`，`internal/arxiv/arxiv.go:37`，8 个字段，同时是 agent 工具的 JSON 形状。
- 结构 `Client`，`internal/arxiv/arxiv.go:49`，两个字段全私有，外部只能经构造函数拿。
- 函数 `NewClient`，`internal/arxiv/arxiv.go:55`，内置 180 秒超时。
- 方法 `Search`，`internal/arxiv/arxiv.go:66`。
- 方法 `DownloadPDF`，`internal/arxiv/arxiv.go:144`。

### 装配与调用方（2 个消费方）

- 装配根 `apps/api/internal/app/app.go:205` 建一个实例，同时喂给 agent 工具与 HTTP，`apps/api/internal/app/app.go:203-206` 的注释说明这个复用。
- HTTP 两个出口都在 `apps/api/internal/api/server.go`：`:887` 调 `Search` 做推荐，`:939` 调 `DownloadPDF` 做下钻入库，字段定义在 `:64`。
- agent 工具 `internal/agent/tool_arxiv_search.go:19-21` 自己声明 `ArxivSearcher` 端口，只要 `Search`，调用点在 `:77`。

### 测试覆盖

`TestSearch_ParsesAtom`（`internal/arxiv/arxiv_test.go:28`）验 Atom 解析与空白折叠；`TestSearch_ClampsMaxResults`（`:51`）验上限夹到 25；`TestSearch_RejectsEmptyQuery`（`:66`）验空 query；`TestSearch_UpstreamStatusIsError`（`:72`）验 429 转错误。

逐函数覆盖率：`Search` 84.1%、`shortenID` 75.0%、`collapseSpace` 100%、`DownloadPDF` **0.0%**。

### 增量在哪

`Search` 有 6 条错误返回加 1 条跳过分支：空 query（`:69`）、URL 解析失败（`:80`）、建请求失败（`:90`）、网络错误（`:96`）、非 200（`:100`）、XML 解码失败（`:105`）、缺 id 或标题的条目丢弃（`:131-133`）。参数校验与错误分类都在这一层完成，不是透传。

`DownloadPDF` 是全包唯一的出站安全边界：host 白名单（`:150-152`）、强制 https（`:153`）、60MB 上限（`:168-176`）。这段代码今天一行测试都没有。

薄在分页与重试：`start` 写死 0（`:84`），429 直接冒到 `apps/api/internal/api/server.go:888` 变 500。两处都没写理由。

### 结论：补强

理由：268 行里只有 71 行测试，没被覆盖的那 34 行恰好是唯一能被打成 SSRF 的入口。它不适用收敛，因为包边界有真实价值，agent 工具层靠 `ArxivSearcher` 端口就能在断网环境测参数解析（`internal/agent/tool_arxiv_search.go:16-21`）。

补强项，从最便宜的开始：

1. 给 `DownloadPDF` 补三条测试（`internal/arxiv/arxiv_test.go` 新增）：非 arxiv host 被拒、超过 60MB 被拒、http 链接改写成 https。三条都能用 `httptest` 覆盖，不需要外网。理由：0% 覆盖，且在安全边界上，成本半小时。
2. `Search` 加退避重试（最多 2 次，读 `Retry-After`），改动点 `internal/arxiv/arxiv.go:94-101`。arXiv 对高频查询返 429 是常态，现在一次 429 就让论文推荐整块 500。
3. 新增 `SearchPaged(ctx, query, start, max)`，把 `:84` 写死的 `start=0` 变成参数。加函数不动现有签名，agent 端口（`tool_arxiv_search.go:19-21`）与 `server.go:887` 都不用改。
4. 把 `maxResultsLimit`（`internal/arxiv/arxiv.go:34`）导出，让工具传 10、推荐传 15 这两个魔数（同文件 `:31-34` 注释）有单一出处。

## 二、internal/recommend（347 行）

### 导出清单

- 结构 `Result`，`internal/recommend/recommend.go:18`。
- 函数 `Build`，`internal/recommend/recommend.go:44`；函数 `QueryForTitles`，`internal/recommend/recommend.go:145`。
- 常量 `VoteUp` / `VoteDown`，`internal/recommend/store.go:14` 与 `:15`。
- 结构 `Store` 与方法 `NewStore` / `Vote` / `Votes`，`internal/recommend/store.go:19`、`:21`、`:24`、`:41`。

### 调用链

只有一个消费方 `apps/api/internal/api/server.go`：字段在 `:65`，`QueryForTitles` 在 `:887`，`Votes` 在 `:896`，`Build` 在 `:897`，`Vote` 在 `:923`。Store 的装配在 `apps/api/internal/app/app.go:265`。全仓 grep 不到第二个 import。

### 测试与盲区

`TestBuildRanksRelevantAndFiltersDown`（`internal/recommend/recommend_test.go:10`）验踩下过滤与 GitHub 加分；`TestBuildDeduplicatesTitles`（`:49`）验标题去重与已入库剔除；`TestQueryForTitles`（`:61`）验关键词拼接与 4 词上限；`TestFindGithub`（`:71`）验正则命中。

逐函数覆盖率：`Build` 86.7%、`QueryForTitles` 92.6%，其余小函数 100%，而 `store.go` 的 `NewStore` / `Vote` / `Votes` 全是 **0.0%**。

盲区有三块：会议或期刊加分（`recommend.go:117-120`）、`limit <= 0` 的默认值（`:45-47`）、`Published` 解析失败时静默跳过加分（`:108`）。

### 真实增量

`Build` 有 5 条过滤分支加 3 类加分：踩过的不推（`:65`）、空标题丢弃（`:69`）、标题归一化去重（`:72-75`）、已入库剔除（`:78-86`）、无关键词重合丢弃（`:97-99`）、三类加分（近 90 天 `:108-111`、开源代码 `:112-116`、会议线索 `:117-120`）。排序是稳定排序加分值降序加时间兜底（`:129-134`）。

打分权重 0.5 / 0.8 / 0.3 原地硬编码，没有出处。`store.go` 是两条 SQL 的薄包装（`:28-33`、`:46-49`），逻辑量为零。

### 结论：收敛

理由三条，都能落到行号：

1. 单一消费方（`server.go` 五处），没有第二个调用方需要这层隔离。
2. 它已经 import `arxiv`（`recommend.go:14`），导出的 `Result.Paper` 直接是 `arxiv.Paper`（`:19`），包边界隔掉的是一个本来就在传的类型。
3. 两个包的注释在互相指认：`internal/arxiv/arxiv.go:31-34` 说"推荐传 15"，`recommend.go:3-5` 说"把 arXiv 的候选论文排序"。同一件事的零件落在两个包，改一处要跳两次。

落点：`Build` / `QueryForTitles` / `tokens` / `normalizeTitle` / `uniqueLimited` / `bestLibraryTitle` / `findGithub` 并入 `internal/arxiv/rank.go`；`Store` 三件并入 `internal/arxiv/feedback.go`；删 `internal/recommend`。

收益：包少一个，`QueryForTitles` 的四词上限与 `maxResultsLimit` 的 25 在同一包内可对照。找推荐逻辑只看一个目录。

风险：`arxiv` 从 268 行涨到约 615 行，仍在可读范围。真正的风险在换数据源那天，Semantic Scholar 与 OpenAlex 都带引用数，届时排序逻辑要按源分叉，得再拆一次。那次成本等于今天一次 `git mv` 加改 6 处 import。

迁移面是两个文件 7 处引用：`apps/api/internal/app/app.go:37` 与 `:265`，`apps/api/internal/api/server.go` 的 `:38` / `:65` / `:887` / `:897` / `:923`；测试文件改名成 `internal/arxiv/rank_test.go`。

## 三、internal/visualize（475 行）

### 对外符号

- 三个 DTO：`Table`（`internal/visualize/visualize.go:26`）、`Series`（`:32`）、`Chart`（`:38`）。
- `Result`（`internal/visualize/visualize.go:47`）把表格、图表与三套生成代码装在一起。
- 入口 `Build`（`internal/visualize/visualize.go:60`）与兜底图注 `FallbackCaption`（`:304`）。

### 调用点

唯一调用点 `apps/api/internal/api/server.go:507`（`VisualizeCSV` handler）。`figureCaption` 在 `:537` 取 `visualize.Chart` 拼提示词，`:513` 用模型润色覆盖兜底图注。

### 测试覆盖情况

`TestBuildBarChart`（`visualize_test.go:8`）验柱状、类别列、两条序列与图注；`TestBuildLineChartNumericAxis`（`:34`）验自动判成折线；`TestBuildHeaderless`（`:48`）验无表头补列名；`TestBuildNoNumeric`（`:62`）验无数值列报错；`TestBuildEmpty`（`:68`）验空输入报错。

逐函数覆盖率：`inferColumns` 100%、`mermaid` 100%、`tikz` 95.5%、`Build` 84.6%、`parseCSV` 74.4%、`normalizeChartType` 72.2%、`matplotlib` 66.7%。测试文件里从未出现 `Matplotlib` 字样。

### 增量与三处缺陷

这是四个模块里最厚的一个。`parseCSV` 有 6 条拒绝与修补分支：解析失败（`visualize.go:119`）、零记录（`:122`）、超 2000 行（`:125`）、超 30 列（`:128`）、只有表头（`:156`）、短行补空长行截断（`:160-167`）。三套生成器各写一份产物：Mermaid 的 `xychart-beta`（`:236`）、TikZ 的 pgfplots（`:272`）、Matplotlib 脚本（`:381`）。

三处行为缺陷，都不属于覆盖不足，是功能做错或做漏：

1. TikZ 恒输出柱状图。`:275` 无条件写 `ybar`，整个 `tikz` 函数（`:272-301`）没引用过 `chart.Type`；对照 `mermaid` 在 `:256` 判 `line`、`matplotlib` 在 `:405` 判 `line`。接口请求折线图时，前端 SVG 是折线、贴进论文的 TikZ 是柱状。
2. 纵轴名字写死"值"。`Build` 在 `:83` 赋 `YLabel: "值"`，而 `Chart.YLabel` 是导出字段（`:41`）却没有任何入口能改，HTTP 层只传 csv / chartType / title（`server.go:507`）。Mermaid `:254`、TikZ `:276`、Matplotlib `:413` 三份产物都带这个字段，兜底图注 `:330` 也用了它。
3. 部分缺失的数值列被静默丢弃。`inferColumns` 要求 `numeric == len(rows)` 才算数值列（`:184`），而类别列又要求 `numeric == 0`（`:186`）。一个 20 行里有 1 行是 `N/A` 的列两边都不算，整列消失且无提示。论文表格里缺测数据很常见。

### 结论：补强

理由：475 行里三套彼此独立的代码生成器，加上 CSV 解析与列推断，是真实能力。它也不该收敛进 handler，纯函数无 IO，是四个模块里最容易测的一块。问题在文件把五种职责塞进 433 行。

值得补的五件事，按收益排序：

1. `tikz` 支持折线（`visualize.go:272-301`）：`chart.Type == "line"` 时去掉 `ybar`、输出 `sharp plot`。补一条 `TestBuildLineChartTikZ` 断言折线产物里没有 `ybar`。这是当前唯一会产生错图的缺陷。
2. `YLabel` 变成 `Build` 的第 4 个参数，handler 从 `VisualizeRequest` 透传。改动面：`visualize.go:60`、`:83`、`server.go:507`，以及 `contracts/openapi.yaml:802` 那段请求体。
3. `inferColumns` 放宽数值判定到"数值占比 ≥ 80% 且至少 2 个"，缺测格按行跳过（`:184`）；`Result` 加 `Warnings []string`，让前端能说"第 2 列有 3 行非数值已跳过"。
4. 补 Matplotlib 断言（现在 66.7% 且测试从未读过 `res.Matplotlib`），固定 radar 分支拼 `series_0 + series_0[:1]` 的形状（`:397`）。只断言字符串，不在 CI 里跑 Python。
5. 拆文件：`parse.go`（`:114-233`）、`render_mermaid.go`（`:236-269`）、`render_tikz.go`（`:272-301`）、`render_matplotlib.go`（`:381-433`）、`caption.go`（`:304-357`）。不改行为，让改 TikZ 的人不用重读 CSV 逻辑。

## 四、internal/pdfparse（293 行）

### 端口与符号

- `Client`（`internal/pdfparse/pdfparse.go:40`）、`NewClient`（`:47`）、`ParsePDF`（`:84`）。
- 端口声明在 `internal/knowledge/port.go:68`，本包不 import knowledge，理由写在 `internal/pdfparse/pdfparse.go:9-11`。

### 装配与调用点

两个装配根都带条件：`apps/api/internal/app/app.go:168-170`、`apps/worker/internal/app/app.go:185-186`，条件都是 `cfg.PDFServiceURL != ""`。唯一使用点在 `internal/knowledge/usecase.go:713`，未配置时的失败分支在 `:707-712`。

### 测试覆盖的分支

`TestParsePDF_MapsBlocksWithPageAndBBox`（`pdfparse_test.go:15`）验页码、bbox 与空文本块丢弃；`TestParsePDF_SplitsTooLongBlock`（`:50`）验 4000 字符切分；`TestParsePDF_DropsNULBytes`（`:68`）验 NUL 剥离；`TestParsePDF_Errors`（`:84`）用四个子用例覆盖未配置、非 200、坏 JSON 与缺 page_count。

逐函数覆盖率：`splitRunes` 100%、`chunksFromBlocks` 86.7%、`ParsePDF` 81.8%、`snippet` 80.0%。

### 增量与两处缺口

五个踩过坑的边界都有实现加注释：NUL 剥离（`:150`，Postgres text 拒 0x00）、无页码块丢弃（`:154-156`）、超长块按 rune 切（`:164` 与 `:179-194`）、错误响应体截断到 500 字符（`:197-204`）、空 blocks 视为成功（`:81-83`）。这一层是真适配层，把 sidecar 的学术结构与 domain 类型之间的语义差别都处理掉了。

薄且空的证据在契约字段：`response.DocID`（`:56`）、`response.Filename`（`:57`）、`Stats.PagesParsed` 与 `Stats.OCRPages`（`:61-64`）、`block.ID`（`:68`）、`block.Level`（`:74`）全部解析后无人读取。sidecar 报了"解析几页、几页走了 OCR"，这一层把它扔了。

两处边界没处理：响应读取用 `io.LimitReader(resp.Body, 64<<20)`（`:114`），超限时静默截断，随后的 `json.Unmarshal` 报 "unexpected end of JSON input"，错误文本把人指向"sidecar 返回坏 JSON"。sidecar 有 `/healthz`（`sidecars/pdf-service/server.py:51`），本包一次都没探过。

### 结论：补强

理由：它是唯一能在 Go 侧替换的边界，且已经在做真实的语义翻译。收敛进 `knowledge` 会破掉 `internal/pdfparse/pdfparse.go:9-11` 刻意维持的零 import 边，代价大于收益。

补强项，先做便宜的：

1. 截断判据：`:114` 改成 `LimitReader(resp.Body, (64<<20)+1)`，再判 `len(raw) > 64<<20` 返回明确错误。写法和 `internal/arxiv/arxiv.go:169-175` 一致，配一条测试。
2. 把 `Stats` 带回上层。最省的做法是把解析器版本串拼成 `pdf-service@ocr:12/541`（不动签名，改 `:131-135` 那段），worker 日志就能回答"这份 PDF 有几页走了 OCR"。
3. 首次解析前探 `/healthz`（`sidecars/pdf-service/server.py:51`），失败时把错误写成"sidecar 未就绪"，而不是让第一份文档卡在 processing。别放进启动阻塞路径，参照 `apps/api/internal/app/app.go:168-170` 的"没配就跳过"。
4. 透传 OCR 策略：`sidecars/pdf-service/server.py:74` 的 `/parse` 支持 `ocr=auto` / `on` / `off`，而 Go 侧 POST 的 URL 没有 query（`internal/pdfparse/pdfparse.go:102`），当前恒为 auto。加 `CONGORAG_PDF_OCR` 让扫描件密集的库能选 off。
5. 删掉未读字段（`DocID` / `Filename` / `block.ID` / `block.Level`），或在注释里写明"仅为契约对齐保留"。四行改动，省掉下一个人一次误解。

## 横向结论

四个模块都小，但小法不同。`arxiv` 与 `pdfparse` 是外部协议的适配层，边界清楚，缺的是测试；`visualize` 是真实能力，缺的是把三种产物写对；`recommend` 是同一能力的零件落到隔壁包，缺的是一个 `mv`。

按修复收益排序，先做三件：`DownloadPDF` 的三条测试（把安全边界从 0% 拉到覆盖）、`tikz` 的折线分支（当前会产出错图）、`visualize.go` 拆文件（后续每次改生成器都省一点）。
