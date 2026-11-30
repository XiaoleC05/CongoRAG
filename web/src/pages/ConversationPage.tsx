import { Send, Square } from 'lucide-react'
import { useEffect, useMemo, useRef, useState } from 'react'
import { useParams } from 'react-router'

import { ErrorText } from '@/components/ErrorText'
import { MessageActions } from '@/components/conversation/MessageActions'
import { MessageBubble } from '@/components/conversation/MessageBubble'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Skeleton } from '@/components/ui/skeleton'
import { useMessages, useSendMessage } from '@/hooks/useMessages'
import { flattenPagesChronologically } from '@/lib/pagination'

/**
 * 聊天页，ChatGPT 式布局（消息区 + 底部输入框），前端引用方案 §2.2。
 *
 * 侧栏这一轮没有会话列表，因为没有"列出全部会话"的端点（见
 * useConversations.ts 的注释），侧栏因此还是知识库列表，不是会话列表；
 * 这个页面本身只管一个会话内部的消息流。
 */
export default function ConversationPage() {
  const { id } = useParams<{ id: string }>()
  const conversationId = id ?? ''

  const {
    data: historyPages,
    isPending,
    error,
    hasNextPage,
    fetchNextPage,
    isFetchingNextPage,
  } = useMessages(conversationId)
  const {
    send,
    retry,
    regenerate,
    stop,
    isStreaming,
    streamingContent,
    pendingCitations,
    groundingReport,
    streamError,
    stoppedIds,
    regeneratedIds,
    activeSource,
  } = useSendMessage(conversationId)

  // 摊平必须按页倒着来。这个列表的分页方向是"第一页给最新的 N 条、翻下一页
  // 拿更早的"，所以 pages[0] 最新、pages[1] 更旧。直接摊平会让更早的消息排在
  // 最新消息的**下面**，整段聊天记录的时间顺序反过来，而且不报错。
  const history = flattenPagesChronologically(historyPages)
  // 「最后一条」的标识：新消息到达时它才变，加载更早的一页时它不变。
  const lastMessageId = history.at(-1)?.id

  const [input, setInput] = useState('')
  const scrollRef = useRef<HTMLDivElement>(null)

  // 滚动只在真的来了一条新消息时触发。原来依赖的是整个 history 数组，
  // 分页之后加载更早的一页也会让它变，视口会被强行拉到底部，用户刚加载
  // 出来的历史一行都看不到。改成依赖"最后一条消息的 id"。
  //
  // 流式内容增长时底部要跟着走，但**不能**按 token 触发平滑滚动：
  // 每个 token 都发一次 smooth 会让浏览器不停重启同一段动画，观感是抖，
  // 代价是每帧重新算一遍布局。这里每帧最多滚一次，且只在用户本来就
  // 停在底部附近时跟：往上翻历史的人不该被拽回来。
  useEffect(() => {
    if (!streamingContent) return
    const anchor = scrollRef.current
    if (!anchor) return
    const frame = requestAnimationFrame(() => {
      if (anchor.getBoundingClientRect().top > window.innerHeight) return
      anchor.scrollIntoView({ block: 'end' })
    })
    return () => cancelAnimationFrame(frame)
  }, [streamingContent])

  // 新消息进来时滚一次到底（平滑），和上面的"跟随"分开：这条只依赖 id。
  useEffect(() => {
    scrollRef.current?.scrollIntoView({ behavior: 'smooth' })
  }, [lastMessageId])

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault()
    const text = input.trim()
    if (!text || isStreaming) return
    setInput('')
    void send(text)
  }

  // 每条回答对应的提问，一次算完整张表。
  //
  // 原来 questionFor(i) 是渲染期现找：每条助手消息在每次渲染里都往回扫一遍，
  // 流式输出每帧都会重渲染整个列表，于是扫描代价按「消息数 × 帧数」算。
  // 表只随历史变化，和历史一起 memo 掉。
  const questions = useMemo(() => {
    const table: (string | null)[] = []
    let latestUser: string | null = null
    for (const message of history) {
      table.push(message.role === 'assistant' ? latestUser : null)
      if (message.role === 'user') latestUser = message.content
    }
    return table
  }, [history])

  /**
   * 这条回答对应的提问，重试 / 重新生成要把同一句话再发一次。
   *
   * 这里往前找最近的一条 user，而不是固定取 i-1：契约里的 role 有四种
   * （system / user / assistant / tool），固定按 i-1 取在出现别的角色时
   * 会拿到一条不是提问的消息，然后把它的正文当成新提问发出去，那种错误
   * 不会报错，只是回答对着一段莫名其妙的话。
   *
   * 找不到就返回 null。第一页是按"最新 N 条"截的，最顶上那一条回答很
   * 可能没有配对的提问；这时两个动作都不渲染（见 MessageActions）。
   */
  const questionFor = (index: number): string | null => questions[index] ?? null

  /** 这条消息是不是正在进行的那次重试 / 重新生成的来源。 */
  const activeKindFor = (messageId: string) =>
    activeSource?.messageId === messageId ? activeSource.kind : null

  return (
    <div className="mx-auto flex h-full max-w-3xl flex-col p-6">
      <ScrollArea className="flex-1">
        <div className="space-y-6 pr-4">
          {isPending ? (
            <div className="space-y-4">
              <Skeleton className="h-16 w-2/3 rounded-2xl" />
              <Skeleton className="ml-auto h-10 w-1/2 rounded-2xl" />
            </div>
          ) : error && history.length === 0 && !isStreaming ? (
            // 整屏报错只在"什么都没得显示"时出现。有历史（或正在流的那一条）
            // 的时候把整段换掉，会把用户正在看的对话连同刚生成的回答一起
            // 抹掉，而库里的东西是好好的。那种情况走下面的非破坏性提示。
            <Alert variant="destructive">
              <AlertTitle>加载失败</AlertTitle>
              <AlertDescription>
                <ErrorText error={error} />
              </AlertDescription>
            </Alert>
          ) : (
            <>
              {/* 刷新失败不清屏。上面那个分支只在没有内容时接管；这里有
                  内容，所以只提示一句。"刚生成的回答看不见了"比"多了
                  一条提示"糟得多。 */}
              {error && (
                <Alert>
                  <AlertTitle>刷新失败</AlertTitle>
                  <AlertDescription>
                    下面显示的还是上一次拿到的内容。
                    <ErrorText error={error} />
                  </AlertDescription>
                </Alert>
              )}
              {/* 「加载更多」放在顶部。这个列表是升序的、最新的在底部，所以
                  更早的消息要往上看，按钮放在消息流上方才符合方向直觉。
                  hasNextPage 为假时按钮整个不渲染，而不是禁用它：禁用会让
                  用户以为"再多等一会儿就有了"。 */}
              {hasNextPage && (
                <div className="flex justify-center">
                  <Button
                    variant="ghost"
                    size="sm"
                    disabled={isFetchingNextPage}
                    onClick={() => void fetchNextPage()}
                  >
                    {isFetchingNextPage ? '加载中…' : '加载更早的消息'}
                  </Button>
                </div>
              )}
              {history.map((m, i) => (
                <div key={m.id}>
                  <MessageBubble
                    role={m.role === 'user' ? 'user' : 'assistant'}
                    content={m.content}
                    citations={m.citations}
                    grounding={m.grounding}
                  />
                  {/* 操作区只给助手消息。缩进对齐气泡（头像 32px + 间距 12px），
                      不然它会挂在头像下面、看起来像另一条消息的一部分。 */}
                  {m.role === 'assistant' && (
                    <MessageActions
                      className="pl-11"
                      status={m.status}
                      question={questionFor(i)}
                      stopped={stoppedIds.includes(m.id)}
                      regenerated={regeneratedIds.includes(m.id)}
                      active={activeKindFor(m.id)}
                      busy={isStreaming}
                      onRetry={() => {
                        const question = questionFor(i)
                        if (question !== null) void retry(m.id, question)
                      }}
                      onRegenerate={() => {
                        const question = questionFor(i)
                        if (question !== null) void regenerate(m.id, question)
                      }}
                    />
                  )}
                </div>
              ))}
            </>
          )}

          {/* 正在流式生成的这一条不在 history 里（它还没有完整落库，或者
              后端已经落库但列表缓存还没作废），单独渲染，done 事件到达后
              invalidateQueries 会让它被 history 里的真实数据接管。 */}
          {isStreaming && (
            <MessageBubble
              role="assistant"
              content={streamingContent}
              citations={pendingCitations}
              pending
            />
          )}

          {/* 科研助手：引用落地检查徽标。done 之前后端发一条 grounding 事件，
              句子级统计回答里的 [n] 是否都能对应到本次下发的 citation，
              把"抗幻觉"从形容词变成可展示的数字。 */}
          {groundingReport !== null && (
            <div className="mx-auto w-full max-w-3xl">
              <span
                className={
                  'inline-flex items-center gap-1 rounded-full px-2.5 py-1 text-xs font-medium ' +
                  (groundingReport.valid
                    ? 'bg-emerald-500/10 text-emerald-600 dark:text-emerald-400'
                    : 'bg-amber-500/10 text-amber-600 dark:text-amber-400')
                }
                title={
                  '共 ' +
                  groundingReport.sentences +
                  ' 句，' +
                  groundingReport.unsupported +
                  ' 句没有可对应的引用；引用编号 ' +
                  groundingReport.validRefs +
                  '/' +
                  groundingReport.refs +
                  ' 合法'
                }
              >
                引用校验：{groundingReport.cited}/{groundingReport.sentences} 句已溯源
                {groundingReport.valid ? ' · 通过' : ' · 部分未溯源'}
              </span>
            </div>
          )}

          {streamError !== null && (
            <Alert variant="destructive">
              <AlertTitle>生成失败</AlertTitle>
              <AlertDescription>
                <ErrorText error={streamError} />
              </AlertDescription>
            </Alert>
          )}

          <div ref={scrollRef} />
        </div>
      </ScrollArea>

      <form onSubmit={handleSubmit} className="mt-4 flex gap-2">
        {/* 流式期间用 readOnly 而不用 disabled（issue #115）。发起一次请求的
            是"在这个输入框里按回车/点发送"，那一刻焦点就在它上面；而浏览器会
            让一个**获得焦点的 disabled 控件**失焦（焦点落到 body），流结束把
            disabled 撤掉时又没有任何代码把焦点还回来，autoFocus 只在挂载时
            生效一次，RouteFocus 明确不抢页面自己已经拿到的焦点
            （AppLayout.tsx）。于是"打字 → 回车 → 打字"这个主循环每一轮都要先
            用鼠标点一下输入框，或者按若干次 Tab。

            readOnly 一个字都改不进去，却不会让元素失焦；它也不像 disabled
            那样被从 Tab 序列和无障碍树里摘出去。对比的另一条路是"流结束后
            focus()"：那要在流收场的**那一刻抢一次焦点**，而用户这时可能正在
            别处操作（点引用角标、点停止），用偶发的抢焦点去换必然发生的失焦
            不划算。不放开焦点，就不需要还。

            提交路径不用改：这时的 input 是空的，handleSubmit 本来就被
            `!text || isStreaming` 挡住。 */}
        <Input
          value={input}
          onChange={(e) => setInput(e.target.value)}
          placeholder="输入消息…"
          readOnly={isStreaming}
          autoFocus
        />
        {/* 发送与停止是同一个位置上的两个状态。流式进行中把发送换成停止
            （issue #79）。"不能后悔"是流式体验里最贵的一课：BYOK 产品里
            每一个 token 都在花用户自己的额度。用的是同一个按钮位置，用户
            不需要去找第二个按钮。

            停止按钮是 type="button"，不是提交：留成 submit 的话，点它会先
            触发一次表单提交（handleSubmit 被 isStreaming 挡住，但那是一次
            白跑的路径，而且语义是错的）。

            两个按钮都只有图标，必须自带可访问名（README §14）。
            这是审计里记着的缺口，做 #79 时一并补上，不然读屏用户听到的
            是"按钮"，而流式过程中那个位置换了功能。 */}
        {isStreaming ? (
          <Button type="button" variant="secondary" onClick={stop} aria-label="停止生成">
            <Square />
          </Button>
        ) : (
          <Button type="submit" disabled={!input.trim()} aria-label="发送">
            <Send />
          </Button>
        )}
      </form>
    </div>
  )
}
