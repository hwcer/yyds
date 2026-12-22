package players

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/hwcer/cosgo/times"
	"github.com/hwcer/logger"
	"github.com/hwcer/yyds/players/player"
)

// 访问、批量锁和 daemon 扫描先登记再判断阶段。通过检查的调用一定已经计入，
// Stopping 后的调用在触碰玩家前返回。迁移队列从投递到执行完毕单独计数。
var occupied atomic.Int64

var (
	flushMu     sync.Mutex
	flushReport *FlushReport
)

// FlushFailed 未能释放的玩家及原因
type FlushFailed struct {
	Uid    string
	Reason string
}

// FlushReport players.Flush 的报告
type FlushReport struct {
	Total     int           //快照时在册玩家对象数(含离线缓存与回收站)
	Released  int           //成功释放(状态已到 Released)
	Failed    []FlushFailed //未能释放的 uid 及原因
	Occupied  int64         //放弃等待时的在途占用计数(等齐则为 0)
	Remaining int           //快照中未释放的对象数，包含 Locked
	Locked    int           //未释放对象中处于 Loading 的数量
	Elapsed   time.Duration
}

// Flush 全量保存并释放所有玩家对象,返回报告。幂等:重复调用返回上次报告
// (flushMu + flushReport;进入权在 cosgo 的 phase CAS——EventTypStopping 只广播一次)。
//
// 唯一装配调用者是 module.go 注册的 EventTypStopping 监听(scc.Cancel 之前执行);
// daemon 的 shutdown 在事件未触发的路径上防御性直调。导出只因跨包(yyds 根),
// 不构成对业务侧的 API 契约。
func Flush() *FlushReport {
	flushMu.Lock()
	defer flushMu.Unlock()
	if flushReport != nil {
		return flushReport
	}
	start := times.Now()
	r := &FlushReport{}

	// 等待已获准的操作归还玩家。计时器独立于业务时间偏移。
	timeout := Options.FlushTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if n := occupied.Load(); n > 0 {
		timer := time.NewTimer(timeout)
		tick := time.NewTicker(20 * time.Millisecond)
		defer timer.Stop()
		defer tick.Stop()
	wait:
		for n > 0 {
			select {
			case <-timer.C:
				r.Occupied = occupied.Load()
				break wait
			case <-tick.C:
				n = occupied.Load()
			}
		}
	}

	if manage == nil {
		// 无玩家容器的进程也要等待已登记的后台任务。
	} else if r.Occupied > 0 {
		// 批量锁可能仍在排队，跨玩家操作也可能临时让锁。此时不能靠锁是否空闲
		// 判定玩家可卸载，更不能阻塞在等取消信号的持锁者上。取消后由 shutdown 补存。
		manage.Range(func(_ string, p *player.Player) bool {
			r.Total++
			r.record(p, "在途超时，待补存")
			return true
		})
	} else {
		rel := collect()
		r.Total = len(rel)
		releaseAll(rel)
		for _, p := range rel {
			if atomic.LoadInt32(&p.Status) == player.StatusReleased {
				r.Released++
			} else {
				r.record(p, "未释放")
			}
		}
	}
	r.Remaining = r.Total - r.Released
	r.Elapsed = times.Now().Sub(start)
	flushReport = r
	logger.Alert("玩家停服保存:total=%d released=%d remaining=%d locked=%d failed=%d occupied=%d elapsed=%v",
		r.Total, r.Released, r.Remaining, r.Locked, len(r.Failed), r.Occupied, r.Elapsed)
	return r
}

func (r *FlushReport) record(p *player.Player, reason string) {
	status := atomic.LoadInt32(&p.Status)
	if status == player.StatusLocked {
		r.Locked++
		return
	}
	r.Failed = append(r.Failed, FlushFailed{Uid: p.Uid(), Reason: reason + " status=" + player.StatusName(status)})
}

// collect 先快照，再补下线事件。释放成功的对象已从管理器删除，残扫只会取到剩余对象。
func collect() []*player.Player {
	var rel []*player.Player
	manage.Range(func(_ string, p *player.Player) bool {
		rel = append(rel, p)
		return true
	})
	for _, p := range rel {
		switch atomic.LoadInt32(&p.Status) {
		case player.StatusConnected:
			runLocked(p, disconnect, offline)
		case player.StatusDisconnect:
			runLocked(p, offline)
		case player.StatusNone:
			//预加载进来、从未上线的玩家:没有下线事件要补,直接推到可释放态。
			//🔴 用 CAS 不用 Store:原先这里是无条件 atomic.Store(Offline),会把
			//Released(执行池刚释放完)和 Terminated(被踢,released 本就接受)一并抹掉 ——
			//前者让已销毁的对象又走一遍释放流程,后者把踢人标记降级成普通离线。
			atomic.CompareAndSwapInt32(&p.Status, player.StatusNone, player.StatusOffline)
		}
	}
	return rel
}
