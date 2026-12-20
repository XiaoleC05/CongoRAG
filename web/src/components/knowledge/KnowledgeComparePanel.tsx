import { useState } from 'react'
import ReactMarkdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { FileText, GitCompareArrows } from 'lucide-react'

import { ErrorText } from '@/components/ErrorText'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { useCompareDraft } from '@/hooks/useDocuments'

type CompareDocument = { id: string; filename: string; status: string }
const maxDocuments = 4

/**
 * 多篇对比问答（科研助手 A6）。
 *
 * 为什么要单独一块 UI：聊天给出的是一段线性叙述，横向比较两篇论文的
 * 差异时要来回翻上下文。这里直接把"按维度组织的对照表 + 综合结论"摆出来，
 * 并把每条依据按文档列在下面，点页码就能回原文核对。
 */
export function KnowledgeComparePanel({
  kbId,
  documents,
}: {
  kbId: string
  documents: readonly CompareDocument[]
}) {
  const [question, setQuestion] = useState('')
  const [selected, setSelected] = useState<string[]>([])
  const [submitError, setSubmitError] = useState<string | null>(null)
  const compare = useCompareDraft(kbId)
  const ready = documents.filter((doc) => doc.status === 'ready')

  const toggleDocument = (id: string) => {
    setSelected((current) =>
      current.includes(id)
        ? current.filter((item) => item !== id)
        : current.length < maxDocuments
          ? [...current, id]
          : current,
    )
    setSubmitError(null)
  }

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault()
    const q = question.trim()
    if (q === '') {
      setSubmitError('先输入要对比的问题')
      return
    }
    if (selected.length === 1 || selected.some((id) => !ready.some((doc) => doc.id === id))) {
      setSubmitError('请选择 2 至 4 篇已完成索引的论文，或清空选择以检索全库')
      return
    }
    setSubmitError(null)
    compare.mutate({ question: q, ...(selected.length > 0 ? { documentIds: selected } : {}) })
  }

  const result = compare.data
  const sources = result?.sources ?? []
  const missingCitation = sources.some((source) => source.cited === 0)
  return (
    <div className="space-y-4">
      <form onSubmit={handleSubmit} className="space-y-3">
        {ready.length > 0 || selected.length > 0 ? (
          <details className="border-border rounded-lg border p-3">
            <summary className="cursor-pointer text-sm font-medium">
              选择对比论文 <span className="text-muted-foreground ml-2 font-normal">
                {selected.length === 0 ? '全库检索' : `已选 ${selected.length} 篇`}
              </span>
            </summary>
            <fieldset className="mt-3">
              <legend className="text-muted-foreground text-xs">可选 2 至 4 篇，也可以留空。</legend>
              <div className="mt-2 grid max-h-44 gap-x-4 gap-y-1 overflow-auto sm:grid-cols-2">
                {ready.map((doc) => {
                  const checked = selected.includes(doc.id)
                  return (
                    <label key={doc.id} className="flex min-w-0 items-start gap-2 py-1 text-sm">
                      <input
                        type="checkbox"
                        className="accent-primary mt-1 size-4 shrink-0"
                        checked={checked}
                        disabled={!checked && selected.length >= maxDocuments}
                        onChange={() => toggleDocument(doc.id)}
                      />
                      <span className="break-all">{doc.filename}</span>
                    </label>
                  )
                })}
              </div>
              {selected.length > 0 ? (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="mt-2"
                  onClick={() => {
                    setSelected([])
                    setSubmitError(null)
                  }}
                >
                  清空选择
                </Button>
              ) : null}
            </fieldset>
          </details>
        ) : null}
        <div className="flex flex-col gap-3 sm:flex-row sm:items-end">
          <div className="min-w-0 flex-1 space-y-1.5">
            <Label htmlFor="compare-question">对比问题</Label>
            <Input
              id="compare-question"
              value={question}
              onChange={(e) => {
                setQuestion(e.target.value)
                setSubmitError(null)
              }}
              placeholder="例如：这些论文如何解决长距离依赖问题？"
              aria-describedby={submitError ? 'compare-error' : undefined}
            />
          </div>
          <Button type="submit" disabled={compare.isPending}>
            <GitCompareArrows />
            {compare.isPending ? '对比中…' : '生成对比'}
          </Button>
        </div>
        {submitError ? (
          <p id="compare-error" role="alert" className="text-destructive text-xs">
            {submitError}
          </p>
        ) : null}
      </form>

      {compare.error ? (
        <Alert variant="destructive">
          <AlertTitle>对比失败</AlertTitle>
          <AlertDescription>
            <ErrorText error={compare.error} />
          </AlertDescription>
        </Alert>
      ) : null}

      {result ? (
        <div className="space-y-4">
          {sources.length > 0 ? (
            <div className="border-border space-y-2 rounded-lg border p-3">
              <h3 className="text-sm font-medium">各篇证据</h3>
              <ul className="space-y-1 text-xs">
                {sources.map((source) => (
                  <li key={source.documentId} className="flex flex-wrap justify-between gap-x-3 gap-y-1">
                    <span className="break-all font-medium">{source.filename}</span>
                    <span className="text-muted-foreground">
                      取到 {source.retrieved} 段 · 引用 {source.cited} 段
                    </span>
                  </li>
                ))}
              </ul>
              {missingCitation && !result.insufficientEvidence && !result.unverifiedAnswer ? (
                <p className="text-muted-foreground text-xs">回答未引用部分文献，请结合下方原文核对。</p>
              ) : null}
            </div>
          ) : null}
          <div className="border-border rounded-xl border p-4">
            <div className="text-muted-foreground mb-2 flex items-center gap-2 text-xs">
              <GitCompareArrows className="size-3.5" />
              {result.insufficientEvidence ? '未生成对比' : result.unverifiedAnswer ? '引用未通过检查' : '对比结果'}
            </div>
            <div className="overflow-x-auto text-sm leading-relaxed [&_h1]:text-lg [&_h2]:text-base [&_h3]:text-sm [&_li]:ml-4 [&_li]:list-disc [&_p]:mb-2 [&_table]:w-full [&_td]:border [&_td]:p-1.5 [&_th]:border [&_th]:bg-muted [&_th]:p-1.5">
              <ReactMarkdown remarkPlugins={[remarkGfm]}>{result.answer}</ReactMarkdown>
            </div>
          </div>

          <div className="space-y-2">
            <div className="text-muted-foreground flex items-center gap-2 text-xs">
              <FileText className="size-3.5" />
              证据（{result.citations.length} 条，[n] 对应这里）
            </div>
            {result.citations.map((c, i) => (
              <div key={c.chunkId} className="border-border rounded-lg border p-3 text-xs">
                <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                  <span className="text-primary font-medium">[{i + 1}]</span>
                  <span className="truncate font-medium">{c.filename}</span>
                  {c.page != null ? (
                    <a
                      className="text-primary hover:underline"
                      href={`/documents/${c.documentId}/reader?page=${c.page}${
                        c.bbox?.length === 4 ? `&bbox=${c.bbox.join(',')}` : ''
                      }`}
                      target="_blank"
                      rel="noreferrer"
                    >
                      第 {c.page} 页 ↗
                    </a>
                  ) : null}
                  {c.sectionPath && c.sectionPath.length > 0 ? (
                    <span className="text-muted-foreground truncate">
                      {c.sectionPath[c.sectionPath.length - 1]}
                    </span>
                  ) : null}
                </div>
                <p className="text-muted-foreground mt-1 line-clamp-2 whitespace-pre-wrap">{c.snippet}</p>
              </div>
            ))}
          </div>
        </div>
      ) : null}
    </div>
  )
}
