# 参与贡献

完整的贡献说明在 [文档站](https://oxelia51.com/docs/contributing/) 和 [site/src/content/docs/docs/contributing.md](site/src/content/docs/docs/contributing.md)。

## 提交前

```bash
make check
```

改到这些地方还要多做一步：

| 改了什么 | 还要做什么 |
| --- | --- |
| `contracts/openapi.yaml` | `make generate`，把 Go 和 TS 产物一起提交 |
| 数据库 schema | 写一对 `up`/`down` 迁移 |
| 对外行为 | 写进 `CHANGELOG.md` 的 `### 行为变更` |
| 站点 | `cd site && pnpm build` |

生成物不要手改。`apps/api/internal/api/generated.go` 和 `packages/api-client/src/schema.d.ts` 都从契约生成。

## 比赛材料不进版本库

`docs/submission/`（技术文档、演示视频、自检清单、评测报告）与它的本地归档副本
`docs/archive/submission/` 只留在磁盘，不提交、不推送。省赛已经结束，国赛复用
同一个项目，规则不变。

两个目录已经写进 `.gitignore`。想在提交时连 `git add -f` 一起拦住，每个克隆做一次：

```bash
git config core.hooksPath .githooks
```

钩子只检查暂存区，命中就拒绝提交并列出文件，不会删任何本地文件。

## 提交信息

用 Conventional Commits：`feat:`、`fix:`、`refactor:`、`docs:`、`test:`、`chore:`。

## 许可证

提交 PR 即表示你同意以 MIT 许可证分发你的贡献。不需要签 CLA。
