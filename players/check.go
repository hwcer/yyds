package players

import (
	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/players/player"
)

// ShutdownReport 保存结果的只读采样。Flush 保留首轮保存时的报告，Remaining 和 Locked
// 来自采样时刻的管理器。两次统计不能相加，同一个玩家可能先失败后成功。
type ShutdownReport struct {
	Flush          *FlushReport  //首轮保存的报告
	Failed         []FlushFailed // 采样时仍未释放的明细，含加载中对象。只供内部排查。
	Remaining      int
	Locked         int
	Occupied       int64
	Unresolved     int64
	ResidualQueues int64
}

// CheckShutdown 只读采样核对结果:首轮保存的报告 + 管理器现状 + 残留队列。
// 调用方传入持久层的未解决计数。Progress(排空检查)的数据源;
// Reset 再武装后 report 为 nil,回到不可读,直到新一轮 Flush 出结果。
func CheckShutdown(unresolved int64) (ShutdownReport, bool) {
	first := Shutdown.report.Load()
	if first == nil {
		return ShutdownReport{}, false
	}
	r := ShutdownReport{
		Flush: first, Occupied: Shutdown.occupied.Load(), Unresolved: unresolved,
		ResidualQueues: updater.ResidualQueues(),
	}
	if manage != nil {
		var final FlushReport
		manage.Range(func(_ string, p *player.Player) bool {
			final.record(p, "采样时未释放")
			return true
		})
		r.Failed = final.Failed
		r.Remaining = len(final.Failed)
		r.Locked = final.Locked
	}
	return r, true
}
