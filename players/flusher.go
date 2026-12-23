package players

import (
	"context"
	"fmt"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/scc"
	"github.com/hwcer/cosgo/times"
	"github.com/hwcer/cosmo"
	"github.com/hwcer/logger"
	"github.com/hwcer/yyds/players/player"
)

// ============================================================================
// Flusher:全量保存的编排对象(F9 终稿,2026-12-22)
// ============================================================================
//
// 停服正确性由 F3 信号内建语序保证(EventTypStopping→Flush 先于 scc.Cancel);
// 本批为「全量保存」新增的全部状态——占用计数、准备门、首次保存报告、
// 可选的运维前置准备(SIGTERM 之前的 Flusher.Prepare)——统一挂在这一个对象上。
// 它与关机解耦:「关机」只是使用场景之一,本质是一次 Flush 的编排。

// Flusher 全局唯一实例
var Flusher = flusher{}

func init() {
	//丢写计数的权威侧在 cosmo(settleFailures 剔除确定性失败时累计),框架侧
	//默认直连;宿主换持久层时直接覆盖本字段即可(退出自检行的计数走
	//ShutdownCheck 回调,与本处互不相关)
	Flusher.Unresolved = cosmo.Unresolved
}

type flusher struct {
	//occupied 在途占用计数:访问、批量锁(含排队)和后台任务先登记再判断阶段,
	//通过检查的调用一定已经计入,Stopping 后的调用在触碰玩家前返回
	occupied atomic.Int64
	//report 首次保存报告,Flush 的幂等凭据。atomic 发布:Store 之前的写入对
	//Load 侧全部可见(与 result 同款),读侧(CheckShutdown/daemon)零锁
	report atomic.Pointer[FlushReport]
	//saving 保存执行权:CAS 选举——信号路径/daemon 防御路径/Prepare worker
	//三方竞争,先到者执行、后到者轮询等同一份报告。与 state 正交:没调过
	//Prepare 的进程(state=Idle)SIGTERM 也要选举保存者,并成一个字段就得从
	//Idle/Working 双源 CAS=重试环
	saving atomic.Bool
	//state 准备轮状态机(Idle→Working→Ready|Failed,一轮一次);离开 Idle 即
	//准备门(单向)——后台任务(occupy)不再开新轮次。result 为终态报告,
	//先 Store 再迁终态
	state  atomic.Int32
	result atomic.Pointer[ShutdownReport]
	//Unresolved 持久层未解决计数回调:init 默认接 cosmo.Unresolved(确定性
	//写失败剔除时的进程累计,非零→准备 FAILED 宁严勿松);宿主可覆盖
	Unresolved func() int64
}

const (
	PrepareIdle    int32 = iota //未发起
	PrepareWorking              //进行中:准备门已关,后台任务不再开新轮次
	PrepareReady                //就绪:可向运维返回 READY(保持停写)
	PrepareFailed               //失败:需人工处理,保留进程禁止自动停服
)

// Occupied 当前在途占用计数
func (f *flusher) Occupied() int64 {
	return f.occupied.Load()
}

// occupy 占用一个在途名额:先登记再过准备门(离开 Idle 或 Stopping 后拒绝)。
// 顺序不能反——先查门再登记的话,查完到登记之间有条缝,Flush 恰好在缝里完成快照。
// 批量锁不走这里:newBatch 内部有自己的登记(含排队段,门查 Available,分层语义)。
func (f *flusher) occupy() bool {
	f.occupied.Add(1)
	if f.state.Load() != PrepareIdle || !phase.Available() {
		f.occupied.Add(-1)
		return false
	}
	return true
}

// Go 带停服门的后台任务:独立协程执行 fn,Flush 等它收尾后才快照保存。
// 返回 false = 未获准(准备门已关),任务不会执行——这是**唯一**需要调用方
// 感知停服的后台任务入口;批量锁等框架管道的感知已内化,不要再用本方法包它们
// (双重登记虽无害但语义混乱)。panic 由 scc 上报。
func (f *flusher) Go(fn func(context.Context)) bool {
	if !f.occupy() {
		logger.Debug("players.Flusher.Go rejected: flush preparing or stopped")
		return false
	}
	scc.SGO(func(ctx context.Context) {
		defer f.occupied.Add(-1)
		fn(ctx)
	})
	return true
}

// Ticker 带停服门的轮次任务:每轮单独登记,等待间隔不占占用;门关后轮次
// 静默跳过(停服尾巴上每 interval 一轮,不值得留痕)。取消方式同 scc.Ticker。
// 适用形态:自己的 goroutine + 定时轮询(如结算 worker);单次后台活用 Go。
func (f *flusher) Ticker(interval time.Duration, fn func(context.Context)) context.CancelFunc {
	return scc.Ticker(interval, func(ctx context.Context) {
		if !f.occupy() {
			return
		}
		defer f.occupied.Add(-1)
		fn(ctx)
	})
}

// FlushFailed 未能释放的玩家及原因
type FlushFailed struct {
	Uid    string
	Reason string
}

// FlushReport Flush 的报告
type FlushReport struct {
	Total     int           //快照时在册玩家对象数(含离线缓存与回收站)
	Released  int           //成功释放(状态已到 Released)
	Failed    []FlushFailed //未能释放的 uid 及原因
	Occupied  int64         //放弃等待时的在途占用计数(等齐则为 0)
	Remaining int           //快照中未释放的对象数，包含 Locked
	Locked    int           //未释放对象中处于 Loading 的数量
	Elapsed   time.Duration
}

func (r *FlushReport) record(p *player.Player, reason string) {
	status := atomic.LoadInt32(&p.Status)
	if status == player.StatusLocked {
		r.Locked++
	}
	r.Failed = append(r.Failed, FlushFailed{Uid: p.Uid(), Reason: reason + " status=" + player.StatusName(status)})
}

// Flush 全量保存并释放所有玩家对象,返回首次报告。幂等:已保存过直接返回。
//
// 执行权靠 saving CAS 选举(2026-12-22 去 flushMu):调用方有三——module.go 注册的
// EventTypStopping 监听(scc.Cancel 之前执行)、daemon 的 shutdown(事件未触发的
// 防御路径)与 Prepare 的 worker。真实并发竞争对只有一个:Prepare worker 先
// 起步、SIGTERM 后到(其余两对按构造有序——事件同步先于 Cancel,daemon 在
// Cancel 之后)。先到者执行,后到者轮询等同一份报告,语义与持锁等待等价。
func (f *flusher) Flush() *FlushReport {
	if r := f.report.Load(); r != nil {
		return r
	}
	if f.saving.CompareAndSwap(false, true) {
		//异常退出且未发布时归还执行权,后来者可重入(对齐持锁版的自愈语义)
		defer func() {
			if f.report.Load() == nil {
				f.saving.Store(false)
			}
		}()
		r := f.save()
		f.report.Store(r)
		return r
	}
	//后到者等报告。无上界——与持锁阻塞等价:保存卡死=要排查的信号,不是要绕过的障碍
	for {
		if r := f.report.Load(); r != nil {
			return r
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// save 胜者的保存执行体(一次性,由 Flush 选举后调用;报告发布在 Flush 内完成)
func (f *flusher) save() *FlushReport {
	start := times.Now()
	r := &FlushReport{}

	// 等待已获准的操作归还玩家。计时器独立于业务时间偏移。
	timeout := Options.FlushTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if n := f.occupied.Load(); n > 0 {
		timer := time.NewTimer(timeout)
		tick := time.NewTicker(20 * time.Millisecond)
		defer timer.Stop()
		defer tick.Stop()
	wait:
		for n > 0 {
			select {
			case <-timer.C:
				r.Occupied = f.occupied.Load()
				break wait
			case <-tick.C:
				n = f.occupied.Load()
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
	logger.Alert("玩家停服保存:total=%d released=%d remaining=%d locked=%d failed=%d occupied=%d elapsed=%v",
		r.Total, r.Released, r.Remaining, r.Locked, len(r.Failed), r.Occupied, r.Elapsed)
	return r
}

// Ready 已达就绪终态(便捷查询;报告与失败原因经 Prepare 的返回值取)
func (f *flusher) Ready() bool { return f.state.Load() == PrepareReady }

// State 当前准备轮状态,取值 PrepareIdle/PrepareWorking/PrepareReady/PrepareFailed
func (f *flusher) State() int32 { return f.state.Load() }

// Prepare 发起/轮询一轮全量保存准备(运维在 SIGTERM 之前的选择性前置)。幂等,等待靠轮询。
//
// 返回 (report, ok):
//
//	ok=false  仍在准备(本次调用若是首次,已拉起准备工作)
//	ok=true   已达终态——report.Ready 即 READY;失败看 Reason
//
// maintain=true 任何一次调用都拉起维护门(phase.Maintain,幂等):客户端请求即刻
// ErrServerMaintain,在途自然排空——运维不必先单独开维护再调准备。门在进程
// 退出前不解除(本版无恢复语义);false 只是「不动」,不会去解别人拉的门,
// 适用于信任网关拦截已在位、不想动 master 侧维护状态的场景。
//
// 调用方(管理 RPC)自行轮询(建议 200ms~1s)并在自身 ctx 超时;超时/断线/
// 未收到终态均不得停服,重连后继续轮询同一轮。只有收到 ok 且 Ready==true
// 对应 READY;零值、缺失的检查结果、RPC 错误都不能放行。
func (f *flusher) Prepare(maintain bool) (ShutdownReport, bool) {
	if maintain {
		phase.Maintain(true)
	}
	if r := f.result.Load(); r != nil {
		return *r, true
	}
	//实例级 CAS:重复调用零额外协程(不经 go 即拒绝)。离开 Idle 即关准备门
	//(occupy 查 state),无需单独的门标志
	if f.state.CompareAndSwap(PrepareIdle, PrepareWorking) {
		go f.worker()
	}
	return ShutdownReport{}, false
}

// worker 准备主体(独立协程,全程锁外):等在途→首次保存→核对循环→终态发布。
// 异常退出也必须发布失败终态——轮询侧不能永远等不到结果。
func (f *flusher) worker() {
	r := ShutdownReport{Reason: "panic"}
	defer func() {
		if e := recover(); e != nil {
			logger.Alert("停服准备异常退出:%v\n%s", e, debug.Stack())
			r = ShutdownReport{Reason: "panic"}
		}
		f.publish(r)
	}()

	//① 等 in-flight 占用归零:新访问已被维护门/网关拦截,这里等的是拦截前已拿到
	// 的调用自然收尾(内部 GM/清欠账不受维护影响)。无上界——占用卡死=要排查的
	// 信号,不是要绕过的障碍(不强杀)
	for f.Occupied() > 0 {
		time.Sleep(20 * time.Millisecond)
	}

	//② 首次保存:保存执行权=Flush 的幂等报告,与信号路径
	//(EventTypStopping→Flush)天然共用——先到者做,后到者复用同一份
	f.Flush()

	//③ 核对循环(采样式,不重放 Flush):残留→主动清欠账(维护期间玩家请求被拒,
	// 殠留没有自然的重试方);未释放→等 daemon 下个 tick(Heartbeat 粒度,典型
	// 等待=数个 daemon 周期);Unresolved>0→FAILED(进程累计口径,宁严勿松,
	// 历史已知项由运维人工放行);全零→READY
	for {
		s, ok := CheckShutdown(f.Unresolved())
		if !ok {
			r = ShutdownReport{Reason: "missing-flush-report"}
			return
		}
		if s.Unresolved != 0 {
			s.Reason = fmt.Sprintf("write-failed %d", s.Unresolved)
			r = s
			return
		}
		if s.ResidualQueues > 0 {
			f.Settle()
		}
		if s.Remaining == 0 && s.ResidualQueues == 0 && s.Occupied == 0 {
			s.Ready = true
			r = s
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// publish 终态发布:先存报告再迁终态,顺序不能反——轮询侧见终态时
// 报告必已就位(原子 Store 先于状态 CAS)。
func (f *flusher) publish(r ShutdownReport) {
	f.result.Store(&r)
	if r.Ready {
		f.state.CompareAndSwap(PrepareWorking, PrepareReady)
		return
	}
	f.state.CompareAndSwap(PrepareWorking, PrepareFailed)
}

// Settle 主动清欠账(F9 洞1):维护期间玩家请求被拒,残留队列没有自然的
// 重试方(新语义欠账只在请求准入的 Reset 清)——替玩家发起一次空请求(锁内
// Reset+Release,不跑业务 handle)。返回仍失败的玩家数,留给下一轮核对重试。
//
// 与 daemon/执行池/信号路径并发安全:同一把玩家锁串行;Range 内只收集不碰锁
// (与 collect 同款规矩,成环理由见 daemon 扫描注释)。
func (f *flusher) Settle() (failed int) {
	if manage == nil {
		return 0
	}
	var list []*player.Player
	manage.Range(func(_ string, p *player.Player) bool {
		if p.Updater != nil && p.Updater.HasResidual() {
			list = append(list, p)
		}
		return true
	})
	for _, p := range list {
		p.Lock()
		if err := p.Reset(); err != nil {
			failed++
			logger.Alert("停服准备清欠账失败 uid:%v err:%v", p.Uid(), err)
		}
		p.Release()
		p.Unlock()
	}
	return failed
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
