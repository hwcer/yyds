package players

import (
	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/players/player"
)

// ShutdownReport 退出核对结果。Flush 保留首轮保存时的报告，Remaining 和 Locked
// 来自残扫后的管理器。两次统计不能相加，同一个玩家可能先失败后成功。
type ShutdownReport struct {
	Flush          *FlushReport  //首轮保存的报告
	Failed         []FlushFailed // 残扫后仍未释放的明细，含加载中对象。只供内部排查。
	Remaining      int
	Locked         int
	Occupied       int64
	Unresolved     int64
	ResidualQueues int64
	//Ready/Reason 由停服准备流程(F9)填写:Ready=true 对应运维 READY;false+Reason
	//为 FAILED(需人工处理)。退出核对(EventTypStopped)构造的报告不含这两项
	//(零值),结论由自检行判定
	Ready  bool
	Reason string
}

// CheckShutdown 只读采样核对结果:首轮保存的报告 + 残扫后的管理器现状 + 残留队列。
// 调用方传入持久层的未解决计数，并与自身的进程标识、关服通知结果合并。
//
// 2026-12-22 F9:停服准备的核对循环与退出自检共用本采集——首次保存未做
// (Shutdown.report 为 nil)时才不可读;不再绑 phase(准备期在 Started、退出期在
// Stopping/Stopped 都合法)。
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
			final.record(p, "残扫后未释放")
			return true
		})
		r.Failed = final.Failed
		r.Remaining = len(final.Failed)
		r.Locked = final.Locked
	}
	return r, true
}
