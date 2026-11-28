package app

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

// apiDrainTimeout 是 api 排空在途请求的预算。
//
// 30 秒是按 api 的收尾动作量出来的。30 分钟是单份文档处理的上限
// （internal/knowledge/river.go 的 documentProcessingTimeout），那是 worker 的事，
// 跟 api 无关：api 关停时要做的收尾只有一次 messages UPDATE、一次
// conversation_events INSERT 和一次 socket 写，在回环地址上是毫秒级。
// 30 秒是兜底上限，不是预计耗时。
//
// 它和 SSE 心跳也是对齐的。v6.4.0 起 apps/api/internal/api/sse.go 有 15 秒的
// 空闲心跳（注释帧 keep-alive）。30 秒正好是该间隔的两倍：排空阶段即使
// 客户端一直不读，心跳也还会替连接续命几次，然后这个兜底上限才强关。
//
// 它属于进程语义而不是部署配置，所以不放进 platform.Config：换一台机器、
// 换一个部署形态都不该改变它。
const apiDrainTimeout = 30 * time.Second

// drain 编排一次 api 关停：先拒新请求，再取消在途请求，最后在超时后强关连接。
//
// 返回非 nil 表示优雅排空没有在 timeout 内完成，连接已被强制关闭。
//
// 抽成函数是为了能被测：关停是全进程唯一一处跑错了不报错、只在退出时
// 表现为卡住的逻辑，没法靠读代码验收。
func drain(httpSrv *http.Server, cancelRoot context.CancelFunc, timeout time.Duration, logger *slog.Logger) error {
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), timeout)
	defer cancelDrain()

	// 先在后台关掉监听（拒新请求），紧接着取消在途请求的 ctx。
	//
	// 这两步的顺序有意为之。Shutdown 立刻关闭 listener，但会一直等活跃 handler
	// 返回。如果反过来先 cancelRoot，这两步之间那个微秒级窗口里被接受的
	// 请求会拿到一个已经取消的 ctx（表现为 500，而不是连接被拒）。
	// 窗口极小，但技术方案 §三 把拒新请求排在排空 SSE 之前，照做。
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- httpSrv.Shutdown(drainCtx) }()

	// 这一步就是 SSE 的排空机制，sse.go 一行都不用改：
	// sseSink.Done() 返回的正是 c.Request.Context().Done()，而装配根给
	// http.Server 设了 BaseContext 把每个请求的 ctx 都挂在 rootCtx 上，
	// 所以 cancelRoot() 会让所有在途 handler 立刻观察到取消。
	//
	// 取消请求 ctx 不会让收尾写入丢掉。conversation 的 failMessage（把已生成
	// 的内容落成 failed 终态）和 Send 外层补发 error 帧都用 context.Background()
	// 写库；agent 侧所有写库走 detachedWriteCtx。所以半截回答不会被永久留在
	// streaming 状态。
	cancelRoot()

	if err := <-shutdownDone; err != nil {
		// Close 这个兜底不能省。sse.go 的 Emit 是直接往 ResponseWriter 写
		// （fmt.Fprintf）。客户端的 TCP 接收窗口满的时候，这次写会阻塞，而且
		// 不受 ctx 取消影响，handler 因此不会返回，Shutdown 只能干等到 drainCtx
		// 到期。没有 Close 的话，关停会从 30 秒变成永不返回，用户只能强杀进程。
		//
		// 同一处兜底也覆盖 Eino 那条链：Recv() 不接受 ctx，它能否被唤醒
		// 取决于上游 HTTP 客户端是否响应取消，本仓看不到。
		_ = httpSrv.Close()
		return err
	}
	return nil
}
