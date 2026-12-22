package players

import (
	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/players/player"
)

// ShutdownReport 退出核对结果。Flush 保留首次保存时的报告，Remaining 和 Locked
// 来自残扫后的管理器。两次统计不能相加，同一个玩家可能先失败后成功。
type ShutdownReport struct {
	Flush          *FlushReport
	Failed         []FlushFailed // 残扫后仍未释放的明细，含加载中对象。只供内部排查。
	Remaining      int
	Locked         int
	Occupied       int64
	Unresolved     int64
	ResidualQueues int64
	WriteSequence  uint64
}

// CheckShutdown 在 EventTypStopped 读取最终值。调用方传入持久层的未解决计数，
// 并与自身的进程标识、关服通知结果合并。未完成停止时不产生可用于放行的报告。
func CheckShutdown(unresolved int64) (ShutdownReport, bool) {
	if !phase.Is(phase.Stopped) {
		return ShutdownReport{}, false
	}
	flushMu.Lock()
	first := flushReport
	flushMu.Unlock()
	if first == nil {
		return ShutdownReport{}, false
	}
	r := ShutdownReport{
		Flush: first, Occupied: occupied.Load(), Unresolved: unresolved,
		ResidualQueues: updater.ResidualQueues(), WriteSequence: updater.WriteSequence(),
	}
	if manage != nil {
		var final FlushReport
		manage.Range(func(_ string, p *player.Player) bool {
			final.record(p, "残扫后未释放")
			return true
		})
		r.Failed = final.Failed
		r.Remaining = len(final.Failed)
		r.Locked = final.Locked
	}
	return r, true
}
