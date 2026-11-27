#!/usr/bin/env node
// compare_baselines.mjs —— 同一份评测集上的对照实验。
//
// 【它回答的问题】evals/run_eval.mjs 给的是"CongoRAG 这个产品"的分数。一个
// 分数单独存在没有意义：0.9 是好还是不好，取决于"什么都不做"能拿多少。这个
// 脚本把同一份 corpus + dataset 喂给两种更简单的做法，用同一套判据（
// evals/lib/score.mjs 的 scoreQuestion / summarise）打分，让三列数字可以直接
// 横向读：
//
//   vector  纯向量 RAG：分块 → embedding → 余弦 top-K → 拼进提示词 → 回答。
//           没有 FTS、没有 RRF、没有引用落地检查、没有无证据拒答闸门。
//   long    长上下文直塞：不检索，整个语料塞进提示词。它是"检索到底有没有用"
//           的对照组：语料塞得下的时候，它的 context recall 按定义就是 1。
//   congorag 产品基线，从 evals/baseline.json 读（需要先跑过 run_eval.mjs）。
//
// 【口径一致在哪里】三条路径的 citations 都表示"这段内容进入了模型上下文"，
// 判据都是"人工写的锚点有没有出现在这些片段里"、"facts 有没有出现"、"该拒答
// 的时候拒没拒"。不一致的地方写在 README：vector 用的是本脚本的朴素分块，不是
// 产品流水线；long 的"引用"只有一条整语料；产品路径的分块来自真实上传。
//
// 【RAGFlow 为什么不在这张表里】它要一套独立的容器栈（镜像 + 向量库 + 解析
// 服务）。这台机器拉不到镜像（docker.io 不可达），也没有它的 workspace / key，
// 所以没有数字。缺什么、怎么补，写进 evals/README.md 的对照一节。

import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

import {
  loadCorpus,
  loadDataset,
  validateDataset,
  datasetStats,
  corpusHash,
  defaultCorpusDir,
  defaultDatasetPath,
} from './lib/resolve.mjs'

import { scoreQuestion, summarise, DEFAULT_K_VALUES } from './lib/score.mjs'

const HERE = path.dirname(fileURLToPath(import.meta.url))

const HELP = `用法: node evals/compare_baselines.mjs [选项]

在同一份评测集上跑对照系统，输出与 evals/baseline.json 同口径的对比表。

需要的环境变量（OpenAI 兼容端点）
  CONGORAG_EVAL_BASE_URL    默认 https://api.siliconflow.cn/v1
  CONGORAG_EVAL_API_KEY     必填
  CONGORAG_EVAL_EMBED_MODEL 默认 BAAI/bge-m3（必须与产品基线同一模型，否则不可比）
  CONGORAG_EVAL_CHAT_MODEL  默认 Qwen/Qwen2.5-7B-Instruct

选项
  --systems vector,long     要跑哪些对照（默认两个都跑）
  --top-k N                 向量检索取前 N 块，默认 5（与产品的 defaultTopK 一致）
  --max-chars N             长上下文直塞的语料上限，默认 60000；超了从尾部截断并在报告里标注
  --temperature N           传给 chat 的 temperature；默认不传（产品契约里也没有）
  --out FILE                结果文件，默认 evals/results/compare-<时间戳>.json
  --help                    这一页

退出码：0 跑完；64 参数/环境不对；66 上游模型接口出错；70 内部错误。
`

const EXIT = { OK: 0, USAGE: 64, UPSTREAM: 66, INTERNAL: 70 }

class UsageError extends Error {}

function parseArgs(argv) {
  const args = {
    systems: ['vector', 'long'],
    topK: 5,
    maxChars: 60000,
    temperature: null,
    out: null,
    help: false,
  }
  for (let i = 0; i < argv.length; i += 1) {
    const a = argv[i]
    const next = () => {
      const v = argv[i + 1]
      if (v === undefined || v.startsWith('--')) throw new UsageError(`${a} 后面缺少值`)
      i += 1
      return v
    }
    switch (a) {
      case '--help':
      case '-h':
        args.help = true
        break
      case '--systems':
        args.systems = next()
          .split(',')
          .map((s) => s.trim())
          .filter(Boolean)
        for (const s of args.systems) {
          if (s !== 'vector' && s !== 'long') throw new UsageError(`不认识的对照系统: ${s}`)
        }
        break
      case '--top-k': {
        const n = Number(next())
        if (!Number.isInteger(n) || n < 1) throw new UsageError('--top-k 必须是正整数')
        args.topK = n
        break
      }
      case '--max-chars': {
        const n = Number(next())
        if (!Number.isInteger(n) || n < 1) throw new UsageError('--max-chars 必须是正整数')
        args.maxChars = n
        break
      }
      case '--temperature': {
        const n = Number(next())
        if (Number.isNaN(n)) throw new UsageError('--temperature 必须是数字')
        args.temperature = n
        break
      }
      case '--out':
        args.out = next()
        break
      default:
        throw new UsageError(`不认识的参数: ${a}`)
    }
  }
  return args
}

// ── 模型接口 ───────────────────────────────────────────────────

function llmConfig() {
  const baseUrl = (process.env.CONGORAG_EVAL_BASE_URL ?? 'https://api.siliconflow.cn/v1').replace(
    /\/+$/,
    '',
  )
  const apiKey = process.env.CONGORAG_EVAL_API_KEY ?? ''
  const embedModel = process.env.CONGORAG_EVAL_EMBED_MODEL ?? 'BAAI/bge-m3'
  const chatModel = process.env.CONGORAG_EVAL_CHAT_MODEL ?? 'Qwen/Qwen2.5-7B-Instruct'
  if (!apiKey) throw new UsageError('CONGORAG_EVAL_API_KEY 没设')
  return { baseUrl, apiKey, embedModel, chatModel }
}

async function postJson(cfg, endpoint, body) {
  let lastErr = null
  for (let attempt = 1; attempt <= 3; attempt += 1) {
    try {
      const resp = await fetch(`${cfg.baseUrl}${endpoint}`, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          Authorization: `Bearer ${cfg.apiKey}`,
        },
        body: JSON.stringify(body),
      })
      const text = await resp.text()
      if (!resp.ok) {
        // 带上请求形状（模型、条数、字符数），出 400 时不用再猜是哪个参数不对。
        const shape = `model=${body.model} inputs=${Array.isArray(body.input) ? body.input.length : 1} chars=${Array.isArray(body.input) ? body.input.reduce((n, s) => n + String(s).length, 0) : String(body.input ?? '').length}`
        lastErr = new Error(`${endpoint} HTTP ${resp.status} (${shape}): ${text.slice(0, 300)}`)
        // 4xx 里只有 429 值得重试，其余是请求本身有问题。
        if (resp.status !== 429 && resp.status < 500) throw lastErr
      } else {
        return JSON.parse(text)
      }
    } catch (err) {
      lastErr = err
      if (err instanceof Error && /HTTP 4\d\d/.test(err.message) && !/HTTP 429/.test(err.message))
        throw err
    }
    await new Promise((r) => setTimeout(r, 500 * attempt))
  }
  throw lastErr ?? new Error(`${endpoint} 失败`)
}

async function embedTexts(cfg, texts, batchSize = 16) {
  const out = []
  for (let i = 0; i < texts.length; i += batchSize) {
    const batch = texts.slice(i, i + batchSize)
    const body = await postJson(cfg, '/embeddings', { model: cfg.embedModel, input: batch })
    const data = body.data ?? []
    if (data.length !== batch.length) {
      throw new Error(`embedding 返回条数不对：要 ${batch.length}，给 ${data.length}`)
    }
    for (const row of data) out.push(row.embedding)
  }
  return out
}

async function chat(cfg, messages, temperature) {
  const body = { model: cfg.chatModel, messages }
  if (temperature !== null) body.temperature = temperature
  const resp = await postJson(cfg, '/chat/completions', body)
  const choice = resp.choices?.[0]
  if (!choice) throw new Error('chat 返回里没有 choices')
  return choice.message?.content ?? ''
}

// ── 分块：与产品流水线同一条规则（按空行分段，贪心装进 <= maxChars 的块）──

export function chunkCorpus(corpus, maxChars = 1200) {
  const chunks = []
  for (const file of corpus) {
    const paragraphs = file.text
      .split(/\n\s*\n/)
      .map((p) => p.trim())
      .filter(Boolean)
    let cur = ''
    for (const p of paragraphs) {
      if (cur === '') {
        cur = p
        continue
      }
      if ((cur + '\n\n' + p).length <= maxChars) {
        cur = cur + '\n\n' + p
      } else {
        chunks.push({ filename: file.name, text: cur })
        cur = p
      }
    }
    if (cur !== '') chunks.push({ filename: file.name, text: cur })
  }
  return chunks
}

function cosine(a, b) {
  let dot = 0
  let na = 0
  let nb = 0
  for (let i = 0; i < a.length; i += 1) {
    dot += a[i] * b[i]
    na += a[i] * a[i]
    nb += b[i] * b[i]
  }
  if (na === 0 || nb === 0) return 0
  return dot / (Math.sqrt(na) * Math.sqrt(nb))
}

const SYSTEM_PROMPT =
  '你是一个检索增强问答助手。只依据用户给出的资料回答；资料里没有的信息就直接说没找到或没有包含，' +
  '不要用常识补全。回答用中文，尽量简短。'

// ── 两个对照系统 ───────────────────────────────────────────────

async function runVector(cfg, corpus, dataset, args) {
  const chunks = chunkCorpus(corpus)
  const chunkVectors = await embedTexts(
    cfg,
    chunks.map((c) => c.text),
  )
  const records = []
  // dataset 的每一项是 { line, hash, question }，问题本体在 .question 里。
  for (const entry of dataset) {
    const q = entry.question
    const [qv] = await embedTexts(cfg, [q.question])
    const ranked = chunks
      .map((c, i) => ({ c, score: cosine(qv, chunkVectors[i]) }))
      .sort((x, y) => y.score - x.score)
      .slice(0, args.topK)
    const context = ranked
      .map((r, i) => `[${i + 1}] 来自 ${r.c.filename}\n${r.c.text}`)
      .join('\n\n')
    const answer = await chat(
      cfg,
      [
        { role: 'system', content: SYSTEM_PROMPT },
        { role: 'user', content: `资料：\n${context}\n\n问题：${q.question}` },
      ],
      args.temperature,
    )
    records.push(
      scoreQuestion(q, { citations: ranked.map((r) => ({ snippet: r.c.text })), answer }),
    )
  }
  return { records, chunks: chunks.length }
}

async function runLong(cfg, corpus, dataset, args) {
  let whole = corpus.map((f) => `### ${f.name}\n${f.text}`).join('\n\n')
  let truncated = false
  if (whole.length > args.maxChars) {
    whole = whole.slice(0, args.maxChars)
    truncated = true
  }
  const records = []
  for (const entry of dataset) {
    const q = entry.question
    const answer = await chat(
      cfg,
      [
        { role: 'system', content: SYSTEM_PROMPT },
        { role: 'user', content: `资料：\n${whole}\n\n问题：${q.question}` },
      ],
      args.temperature,
    )
    // 长上下文的"引用"就是整份语料：它确实全部进了模型上下文。
    records.push(scoreQuestion(q, { citations: [{ snippet: whole }], answer }))
  }
  return { records, truncated, chars: whole.length }
}

// ── 输出 ───────────────────────────────────────────────────────

function pct(v) {
  if (typeof v !== 'number' || Number.isNaN(v)) return '—'
  return `${(v * 100).toFixed(1)}%`
}

function row(label, summary) {
  const m = summary.metrics
  return [
    label.padEnd(12),
    `${summary.counts.passed}/${summary.counts.total}`.padEnd(8),
    pct(m['context_recall@1'].value).padEnd(7),
    pct(m['context_recall@5'].value).padEnd(7),
    pct(m.mrr.value).padEnd(7),
    pct(m.refusal_accuracy.value).padEnd(7),
    pct(m.wrongly_refused_rate.value).padEnd(7),
    pct(m.facts_hit_rate.value).padEnd(7),
  ].join(' ')
}

function printTable(summaries) {
  const header = [
    '系统'.padEnd(11),
    '单题通过'.padEnd(7),
    'recall1'.padEnd(7),
    'recall5'.padEnd(7),
    'MRR'.padEnd(7),
    '拒答准确'.padEnd(7),
    '误拒率'.padEnd(7),
    'facts'.padEnd(7),
  ].join(' ')
  console.log(header)
  for (const [name, summary] of Object.entries(summaries)) {
    if (!summary) continue
    console.log(row(name, summary))
  }
}

function loadProductBaseline(baselinePath) {
  if (!existsSync(baselinePath)) return { summary: null, reason: 'baseline.json 不存在' }
  const doc = JSON.parse(readFileSync(baselinePath, 'utf8'))
  if (!doc.metrics) return { summary: null, reason: `baseline 状态是 ${doc.status ?? '空'}` }
  return {
    summary: { counts: doc.counts, metrics: doc.metrics },
    reason: `来自 ${path.basename(baselinePath)}（${doc.generatedAt}）`,
  }
}

export async function main(argv = process.argv.slice(2)) {
  const args = parseArgs(argv)
  if (args.help) {
    console.log(HELP)
    return EXIT.OK
  }
  const cfg = llmConfig()
  const corpus = loadCorpus(defaultCorpusDir())
  const dataset = loadDataset(defaultDatasetPath())
  validateDataset(dataset, corpus)

  const stats = datasetStats(dataset)
  console.log(
    `语料 ${corpus.length} 份（指纹 ${corpusHash(corpus).slice(0, 12)}），题目 ${stats.total}（answerable ${stats.answerable} / should_refuse ${stats.should_refuse}）`,
  )
  console.log(`embedding ${cfg.embedModel} · chat ${cfg.chatModel} · topK ${args.topK}\n`)

  const results = {}
  const summaries = {}

  for (const system of args.systems) {
    process.stdout.write(`${system} 跑 ${dataset.length} 题…`)
    const started = Date.now()
    const out =
      system === 'vector'
        ? await runVector(cfg, corpus, dataset, args)
        : await runLong(cfg, corpus, dataset, args)
    const summary = summarise(out.records, { kValues: DEFAULT_K_VALUES })
    summaries[system] = summary
    results[system] = {
      counts: summary.counts,
      metrics: summary.metrics,
      records: out.records.map((r) => ({
        id: r.id,
        class: r.class,
        hitRank: r.hitRank,
        refused: r.refused,
        facts: r.facts,
        citationCount: r.citationCount,
        ok: r.ok,
      })),
      meta: {
        chunks: out.chunks ?? null,
        corpusChars: out.chars ?? null,
        truncated: out.truncated ?? false,
        elapsedMs: Date.now() - started,
      },
    }
    console.log(
      ` 完成，通过 ${summary.counts.passed}/${summary.counts.total}，用时 ${((Date.now() - started) / 1000).toFixed(0)}s`,
    )
  }

  const product = loadProductBaseline(path.join(HERE, 'baseline.json'))
  summaries.congorag = product.summary

  console.log('\n── 同一评测集上的对照（判据同 evals/lib/score.mjs）──')
  printTable(summaries)
  if (product.reason) console.log(`congorag 列：${product.reason}`)
  if (results.long?.meta?.truncated) {
    console.log(
      `⚠ 长上下文直塞被截断到 ${args.maxChars} 字符，"整份语料都在上下文里"这个前提不成立，这一列只能当参考。`,
    )
  }
  console.log(
    '\n注：vector / long 用的是本脚本的朴素分块与提示词，不是产品流水线；三列的口径差异见 evals/README.md。',
  )

  const outPath =
    args.out ??
    path.join(HERE, 'results', `compare-${new Date().toISOString().replace(/[:.]/g, '-')}.json`)
  mkdirSync(path.dirname(outPath), { recursive: true })
  writeFileSync(
    outPath,
    JSON.stringify(
      {
        generatedAt: new Date().toISOString(),
        corpusHash: corpusHash(corpus),
        dataset: stats,
        topK: args.topK,
        maxChars: args.maxChars,
        temperature: args.temperature,
        embeddingModel: cfg.embedModel,
        chatModel: cfg.chatModel,
        systems: results,
        product: product.summary,
      },
      null,
      2,
    ) + '\n',
  )
  console.log(`结果已写入 ${outPath}`)
  return EXIT.OK
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main()
    .then((code) => process.exit(code))
    .catch((err) => {
      console.error(
        err instanceof UsageError ? `用法错误: ${err.message}` : String(err?.stack ?? err),
      )
      process.exit(err instanceof UsageError ? EXIT.USAGE : EXIT.INTERNAL)
    })
}
