// retention.go 是 conversation_events 的回收路径（issue #98）。
//
// 单开一个文件是因为两者方向相反。摘要/偏好/记忆向量那三条周期任务服务的
// 是"从历史里提炼出更紧凑的表示"，剪枝服务的是"把已经过期的原始记录删掉"，
// 一个留、一个删。塞进 memory.go 会让人以为周期任务都在那个文件里，把两者
// 的区别掩盖掉。
package conversation

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/XiaoleC05/CongoRAG/internal/platform"
)

// eventsRetention 是 conversation_events 的保留窗口。
//
// 窗口必须 ≥ 幂等键的保留窗口，因为补发（replayRecordedTurn）读的就是
// 这张表：命中幂等键时装的是"那一轮记下来的事件"。如果那一轮的事件已经
// 被剪掉，补发循环会一条都读不到，然后它会一直等到 replayTimeout 才报
// 错，用户看到的是"重试了 10 分钟然后失败"，比直接说"这一轮太久远了"更糟。
// 所以窗口的下界取 IdempotencyKeyTTL：键一过期，那一轮的事件才不会有第二个
// 读者。
//
// 两个窗口就是这样对上的：事件总是写在它那一轮的幂等键之后，键先预留、
// 再发第一条事件。所以"事件比它的键年轻"，按同一个窗口删事件，永远不会
// 删掉一个还有活键指向的事件。
//
// 不做"run 到终态就剪"，代价正是上面这段：本轮一跑完就删，24 小时内的
// 同键重试全部退化成一个空的补发。用户视角里"重试"和"过了一天再重试"
// 没有区别，撞上哪个是运气。
const eventsRetention = platform.IdempotencyKeyTTL

// eventsPruneInterval 是剪枝任务的运行间隔。
//
// 这个间隔只决定表里最多积压到 24 小时 + 一个 tick 的事件（6 小时 =
// 最多 30 小时），也就是一天 4 次删除；窗口 24 小时本身是硬语义。间隔再短
// 只是把同一条 DELETE 发得更勤，这张表没有 created_at 索引，每次删除都是
// 一次顺序扫描（见 PgRepo.PruneConversationEvents 的说明），没有理由更勤。
const eventsPruneInterval = 6 * time.Hour

// pruneExpiredEvents 删掉保留窗口之外的事件行，由 StartMemoryMaintenance
// 注册的周期任务调用，也可以在测试里直接调用。
//
// 删除本身是幂等的，失败也没关系：下一次 tick 会算出更早的截止时刻再删
// 一次；删掉的行本来就该消失，重复执行不会产生"删多了"的后果。所以这里
// 不需要游标和断点续传，也不用因为一次失败就升级成别的动作。
func (u *Usecase) pruneExpiredEvents(ctx context.Context) error {
	// 截止时刻在 Go 侧算好再传进 SQL，本包所有时间戳都由 Go 侧生成
	// （见 Repo.PruneConversationEvents 的注释），测试才能控制时间。
	cutoff := time.Now().Add(-eventsRetention)
	deleted, err := u.repo.PruneConversationEvents(ctx, u.db, cutoff)
	if err != nil {
		return fmt.Errorf("prune conversation events before %s: %w", cutoff, err)
	}
	if deleted > 0 {
		// 删了多少要有据可查：这是本包唯一一条会真的丢数据的操作，静默的
		// 批量删除以后没人能回答"我昨天的对话事件怎么没了"。
		slog.Default().Info("pruned expired conversation events",
			"deleted", deleted, "cutoff", cutoff)
	}
	return nil
}
