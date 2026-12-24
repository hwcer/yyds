package players

import (
	"context"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hwcer/cosgo"
	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/scc"
	"github.com/hwcer/cosgo/times"
	"github.com/hwcer/cosmo"
	"github.com/hwcer/logger"
	"github.com/hwcer/yyds/players/player"
)

// ============================================================================
// Shutdown:停服运维表面(六接口) + 停服保存的编排对象
// ============================================================================
//
// 运维表面经根包别名 yyds.Shutdown 统一暴露(gomcp 六工具一一对应),实现留在
// players——它深度耦合玩家容器、执行池与释放链:
//
//	Flush()     拉闸+保存:自己的闸(closing,非 phase 维护),只处理数据不关进程
//	Occupied()  就绪查询:请求入口在途数(context 层计数经 func 字段注入),归零即就绪
//	Reset()     反悔:Flush 之后不想关服了,放闸再武装
//	Progress()  排空检查:首轮保存是否成功
//	Close()     关闭服务器(cosgo.Close,自适应:跳过 Flush 直接 Close 也正确)
//	Force()     强制收尾(强退前的体面变体,带丢失名单)
//
// 注意两个在途口径:Occupied() 是请求入口(handlerCaller)的在途数,运维就绪查询
// 看它;本包的占用计数 occupied(访问、批量锁、后台任务轮次)是保存等待的对象,
// 经 Progress/报告露头,不单独做运维口。
//
// 停服正确性由信号内建语序保证(EventTypStopping→保存 先于 scc.Cancel);本对象为
// 停服保存新增的全部状态——占用计数、关服权限、首次保存报告、进度流、强制收尾
// 标志——统一挂在这一个实例上。

// Shutdown 全局唯一实例(指针:根包别名共享同一实例,值拷贝会分家 atomics)
var Shutdown = &shutdown{}

// progressCap 进度流容量。每轮一件、默认 5 秒一轮,这是 8 分多钟的余量;满了丢最旧
const progressCap = 100

func init() {
	//丢写计数的权威侧在 cosmo(settleFailures 剔除确定性失败时累计),框架侧
	//默认直连;宿主换持久层时直接覆盖本字段即可(Progress 的 Unresolved 读它)
	Shutdown.Unresolved = cosmo.Unresolved
	//就绪查询默认恒 0:没有请求入口的进程(world/battle 等不引 yyds/context 的)
	//本就没有在途请求;根包 init 用 context.Occupied 覆盖(handlerCaller 是唯一挂点)
	Shutdown.Occupied = func() int64 { return 0 }
}

// round 一轮保存的通道对:Flush 拿到权限时新建存入 current。run 只 close 自己
// 启动时捕获的这一对——Reset 之后再 Flush 是新一轮,互不串台;读侧(监听器、
// sweep)Load 到哪个就等哪个,拿到已结束的旧轮立即通过
type round struct {
	done     chan struct{}
	progress chan RetryEvent
}

type shutdown struct {
	//occupied 在途占用计数:访问、批量锁(含排队)和后台任务先登记再判断阶段,
	//通过检查的调用一定已经计入,Stopping 后的调用在触碰玩家前返回
	occupied atomic.Int64
	//closing 关服权限:Flush 对它做 CAS,首个调用者拿到权限,一轮一次。
	//它同时是闸——置位后请求(Serviceable)和新的后台任务轮次(occupy)一律拒绝,
	//已获准的在途操作照常做完;Reset 复位放闸
	closing atomic.Bool
	//report 首次保存报告。atomic 发布:Store 之前的写入对 Load 侧全部可见,
	//读侧(CheckShutdown/Progress)零锁。保存异常中止时为 nil
	report atomic.Pointer[FlushReport]
	//final 首轮保存的最终事件(进度流关闭前的最后一件),sweep 据此判断是否已强制收尾
	final atomic.Pointer[RetryEvent]
	//current 本轮通道对:Flush 的 CAS 成功后新建存入,sweep 经它等本轮结束
	current atomic.Pointer[round]
	//startMu 管理口互斥(Flush 发起 × Reset 再武装):两段「查前置+CAS+清场」
	//各自不原子,交错会出现 Reset 清掉新一轮报告的窗口——这是一对真实并发,
	//锁只罩管理口,保存协程(run/save)不经此锁
	startMu sync.Mutex
	//force 强制收尾标志(首轮保存期间置位才有意义):重试循环见到它就只做完
	//手上这一轮——落在轮间等待里则再起一轮——然后不再等待、带着剩余对象返回;
	//等在途归还的等待同样提前结束。只置位不复位(Reset 再武装时清),置位入口由调用方决定
	force atomic.Bool
	//saveAt 停服保存流程的起点(unix 纳秒,只记第一次:准备流程先等在途再保存,
	//elapsed 从最早的那一步起算),事件与汇总行的 elapsed 从这里起算
	saveAt atomic.Int64
	//Unresolved 持久层未解决计数回调:init 默认接 cosmo.Unresolved(确定性
	//写失败剔除时的进程累计,非零→排空检查报未解决,宁严勿松);宿主可覆盖
	Unresolved func() int64
	//Occupied 就绪查询:请求入口当前在途数,归零即已就绪。init 默认恒 0,
	//根包(yyds)接线 context.Occupied(handlerCaller 在任何门禁判断之前 +1/defer -1,
	//含即将被拒的请求)——players 不能反向 import context(环),经 func 字段注入,
	//与 Unresolved 同款;收口=yyds.Shutdown,运维只看那一处
	Occupied func() int64
}

// occupy 占用一个在途名额:先登记再过闸(已发起停服保存或 Stopping 后拒绝)。
// 顺序不能反——先查闸再登记的话,查完到登记之间有条缝,保存恰好在缝里完成快照。
// 批量锁不走这里:newBatch 内部有自己的登记(含排队段,闸查 Available,分层语义)。
func (f *shutdown) occupy() bool {
	f.occupied.Add(1)
	if f.closing.Load() || !phase.Available() {
		f.occupied.Add(-1)
		return false
	}
	return true
}

// Go 带停服门的后台任务:独立协程执行 fn,保存等它收尾后才快照释放。
// 返回 false = 未获准(闸已关),任务不会执行——这是**唯一**需要调用方
// 感知停服的后台任务入口;批量锁等框架管道的感知已内化,不要再用本方法包它们
// (双重登记虽无害但语义混乱)。panic 由 scc 上报。
func (f *shutdown) Go(fn func(context.Context)) bool {
	if !f.occupy() {
		logger.Debug("players.Shutdown.Go rejected: shutdown started or stopped")
		return false
	}
	scc.SGO(func(ctx context.Context) {
		defer f.occupied.Add(-1)
		fn(ctx)
	})
	return true
}

// Ticker 带停服门的轮次任务:每轮单独登记,等待间隔不占占用;闸关后轮次
// 静默跳过(停服尾巴上每 interval 一轮,不值得留痕)。取消方式同 scc.Ticker。
// 适用形态:自己的 goroutine + 定时轮询(如结算 worker);单次后台活用 Go。
func (f *shutdown) Ticker(interval time.Duration, fn func(context.Context)) context.CancelFunc {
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

// FlushReport 停服保存的报告:谁存了、谁没存
type FlushReport struct {
	Total     int           //快照时在册玩家对象数(含离线缓存与回收站)
	Released  int           //成功释放(状态已到 Released)
	Failed    []FlushFailed //未能释放的 uid 及原因;强制收尾时即丢失名单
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

// RetryState 停服保存每一轮结束时的状态
type RetryState int32

const (
	RetryBusy    RetryState = iota + 1 //还没起轮:在等在途占用归还
	RetryFail                          //这一轮之后仍有对象没释放,继续重试
	RetrySuccess                       //全部释放
	RetryForced                        //强制收尾:仍有对象没释放,不再等待
)

// String 状态词(枚举名的小写),汇总行里的 shutdown-retry= 取自这里
func (s RetryState) String() string {
	switch s {
	case RetryBusy:
		return "busy"
	case RetryFail:
		return "fail"
	case RetrySuccess:
		return "success"
	case RetryForced:
		return "forced"
	}
	return "unknown"
}

// RetryEvent 停服保存一轮的结果,经进度流投递给关服权限的持有者
type RetryEvent struct {
	State     RetryState
	Round     int           //第几轮;还没起过轮为 0
	Remaining int           //这一轮之后仍未释放的对象数(Busy 为在途占用数)
	Error     error         //这一轮未释放的主要原因(出现次数最多的那个);RetrySuccess 时为 nil
	Elapsed   time.Duration //自停服保存流程起点起算
	Report    *FlushReport  //仅最终事件带:进度流关闭前的最后一件
}

// line 汇总行的正文(不含「玩家停服保存重试:」前缀)。它只是本事件的格式化输出,
// 进程外的运维工具只能靠日志;键值对形式,按 shutdown-retry= 取状态:
//
//	shutdown-retry=busy round=1 remaining=3 elapsed=30s reason="在途请求未归还"
//	shutdown-retry=fail round=3 remaining=12 elapsed=35s reason="connection refused"
//	shutdown-retry=success round=5 elapsed=25s
//	shutdown-retry=forced round=8 remaining=4 elapsed=1m40s reason="connection refused"
func (e RetryEvent) line() string {
	if e.State == RetrySuccess {
		return fmt.Sprintf("shutdown-retry=%s round=%d elapsed=%v", e.State, e.Round, e.Elapsed)
	}
	reason := ""
	if e.Error != nil {
		reason = e.Error.Error()
	}
	return fmt.Sprintf("shutdown-retry=%s round=%d remaining=%d elapsed=%v reason=%q",
		e.State, e.Round, e.Remaining, e.Elapsed, reason)
}

// Flush 发起停服保存(拉闸+数据,不关进程),一轮一次:关门,另起协程保存,返回进度流。
//
// 关服权限:对关门标志做 CAS,首个调用者拿到权限 (progress, true),其余调用者
// 返回 (nil, false)——不等、不读流、不拿结果。正常只会发起一次,谁来发起都行:
// 信号路径上是 EventTypStopping 的监听器,脚本路径上是运维那一侧(gomcp
// shutdown_flush)。本轮之后的路只有两条:Close 关服,或 Reset 放闸反悔。
//
// 闸是自己的 closing 标志(不是 phase 维护):置位即拒绝新的请求与后台任务轮次,
// 已获准的在途操作照常做完;客户端请求入口从此回 ErrServerClosed。
//
// 权限持有者自己保存和处理这条流:每轮结束投一件 RetryEvent,首轮保存结束时投
// 最终事件(带 Report)并关闭。最后一件看结果:
//
//	RetrySuccess  全部释放
//	RetryForced   强制收尾,没保存的对象在 Report.Failed
//	RetryFail     没存完就不再重试(重试间隔为零),余下的交给退出前的残扫
//	RetryBusy     等在途归还超时或被强制截断,让位给退出前的残扫
//
// RetryFail / RetryBusy 之后残扫只能看日志和汇总行:残扫在 scc.Cancel 之后,
// 那时这条流已经关闭。
//
// 调用方不被阻塞:保存跑在另一个协程里,投递永不等待,读不读、何时读由调用方定。
// 只能有一个读者——通道里的东西取走即没。保存异常中止时报告留空、堆栈进告警。
// 不读流也不丢信息:排空检查走 Progress,终态字段就是流里最后一件的镜像。
func (f *shutdown) Flush() (<-chan RetryEvent, bool) {
	f.startMu.Lock()
	defer f.startMu.Unlock()
	if !f.closing.CompareAndSwap(false, true) {
		return nil, false
	}
	r := &round{done: make(chan struct{}), progress: make(chan RetryEvent, progressCap)}
	f.current.Store(r)
	go f.run(r)
	return r.progress, true
}

// run 首轮保存的协程:保存、发布报告、投最终事件、关闭进度流。
// 不用 scc 起它:daemon 的残扫发生在 scc.Cancel 之后,那时不能依赖 scc 起协程
func (f *shutdown) run(r *round) {
	defer close(r.done)
	defer close(r.progress)
	defer func() {
		if e := recover(); e != nil {
			logger.Alert("玩家停服保存异常中止:%v\n%s", e, debug.Stack())
		}
	}()
	f.report.Store(f.save(r))
}

// save 首轮保存的执行体:等在途、释放、重试,直到全部释放或让位;结束时投最终事件
func (f *shutdown) save(r *round) (rep *FlushReport) {
	start := times.Now()
	f.saveAt.CompareAndSwap(0, start.UnixNano())
	rep = &FlushReport{}
	e := RetryEvent{State: RetrySuccess}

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
				rep.Occupied = f.occupied.Load()
				break wait
			case <-tick.C:
				//强制收尾:不再等在途归还,记下当前占用交给兜底残扫
				if f.force.Load() {
					rep.Occupied = f.occupied.Load()
					break wait
				}
				n = f.occupied.Load()
			}
		}
	}

	if manage == nil {
		// 无玩家容器的进程也要等待已登记的后台任务。
	} else if rep.Occupied > 0 {
		// 批量锁可能仍在排队，跨玩家操作也可能临时让锁。此时不能靠锁是否空闲
		// 判定玩家可卸载，更不能阻塞在等取消信号的持锁者上。取消后由 sweep 补存。
		manage.Range(func(_ string, p *player.Player) bool {
			rep.Total++
			rep.record(p, "在途超时，待补存")
			return true
		})
		e.State, e.Error = RetryBusy, ErrInFlight
	} else {
		rel := collect()
		rep.Total = len(rel)
		res := releaseAll(rel, false)
		if res.failed > 0 && retryable() {
			res = f.retry(res, r)
		}
		for _, p := range rel {
			if atomic.LoadInt32(&p.Status) == player.StatusReleased {
				rep.Released++
			} else {
				rep.record(p, "未释放")
			}
		}
		e.Round, e.Remaining, e.Error = res.round, res.failed, res.top
		switch {
		case res.failed == 0:
			e.State = RetrySuccess
		case res.forced:
			e.State = RetryForced
		default:
			e.State = RetryFail
		}
	}
	rep.Remaining = rep.Total - rep.Released
	rep.Elapsed = times.Now().Sub(start)
	logger.Alert("玩家停服保存:total=%d released=%d remaining=%d locked=%d failed=%d occupied=%d elapsed=%v",
		rep.Total, rep.Released, rep.Remaining, rep.Locked, len(rep.Failed), rep.Occupied, rep.Elapsed)

	//busy 还没起轮:remaining 记在途占用数(等的就是它),与等在途归还的汇总行同义;
	//没释放的对象数在 Report.Remaining
	if e.State == RetryBusy {
		e.Remaining = int(rep.Occupied)
	} else {
		e.Remaining = rep.Remaining
	}
	e.Elapsed, e.Report = f.sinceSave(), rep
	f.final.Store(&e)
	r.emit(e)
	//首轮一次全放掉的,汇总行已经说明结果,不再多打一行
	if e.State != RetrySuccess || e.Round > 1 {
		f.log(e)
	}
	return rep
}

// Reset 放闸反悔:Flush 之后不想关闭服务器了——closing 复位、清本轮结果,完整
// 再武装,此后允许再次 Flush(又想保存一次)或直接 Close。
//
// 前置(任一不满足返回 false,幂等可重试):
//
//	进程仍在服务   phase 到 Stopping 即拒绝——停服流程中途反悔会破坏 sweep 与
//	               Stopping 监听器依赖的语序,要反悔必须在还服务着的时候
//	本轮已结束     报告已就位(保存仍在跑不能反悔,等它出结果)
//
// 已释放的玩家不受影响:重新登录按正常路径从库重建;后台任务在放闸后开新轮次。
// 保存异常中止(报告留空)的轮次拒绝 Reset——那是需要人看的现场,不是能反悔的状态。
func (f *shutdown) Reset() bool {
	f.startMu.Lock()
	defer f.startMu.Unlock()
	if !phase.Available() {
		return false
	}
	if f.current.Load() == nil || f.report.Load() == nil {
		return false
	}
	if !f.closing.CompareAndSwap(true, false) {
		return false
	}
	f.report.Store(nil)
	f.final.Store(nil)
	f.force.Store(false)
	f.saveAt.Store(0)
	return true
}

// ProgressReport 排空检查的结果:首轮保存(Flush)是否成功
type ProgressReport struct {
	State      string        `json:"state"`      //none|running|busy|fail|success|forced
	Round      int           `json:"round"`      //终态:重试到第几轮;running 为 0
	Remaining  int           `json:"remaining"`  //终态:管理器现场仍未释放数;running:在途占用
	Reason     string        `json:"reason"`     //终态失败原因(出现次数最多的那个)
	Elapsed    time.Duration `json:"elapsed"`    //自保存流程起点起算
	Report     *FlushReport  `json:"report"`     //终态带:谁存了谁没存
	Residual   int64         `json:"residual"`   //现场:残留写队列(updater)
	Unresolved int64         `json:"unresolved"` //现场:持久层未解决计数(非零宁严勿松)
}

// Progress 排空检查(运维步骤4):首轮保存是否成功。纯读——终态取进度流最后一件
// 的镜像(final),现场值(管理器剩余/残留队列/未解决计数)按 CheckShutdown 口径
// 采样;不读进度流(单读者语义不破)。轮询判据:State=success 且 Remaining/
// Residual/Unresolved 全零即排空;否则看 Reason 与 Report.Failed。
func (f *shutdown) Progress() ProgressReport {
	if !f.closing.Load() || f.current.Load() == nil {
		return ProgressReport{State: "none"}
	}
	e := f.final.Load()
	if e == nil {
		return ProgressReport{State: "running", Remaining: int(f.occupied.Load())}
	}
	p := ProgressReport{
		State: e.State.String(), Round: e.Round, Remaining: e.Remaining,
		Reason: errString(e.Error), Elapsed: e.Elapsed, Report: e.Report,
	}
	if s, ok := CheckShutdown(f.Unresolved()); ok {
		p.Remaining, p.Residual, p.Unresolved = s.Remaining, s.ResidualQueues, s.Unresolved
	}
	return p
}

// Close 关闭服务器(运维步骤5):封装 cosgo.Close——进程自己走优雅停,EventTypStopping
// 的监听器自适应发起保存,跳过 Flush 直接 Close 也正确;Flush 过则快路径。
// 返回 false=已有停止在进行。🔴 阻塞直至退出完成(执行者走完全部停服序)——
// 调用方需要先回包再停(如 MCP 工具)时应另起协程触发。
func (f *shutdown) Close() bool { return cosgo.Close() }

// Force 置位强制收尾:保存不再等待——做完手上这一轮释放(落在轮间等待里则
// 再起一轮)后,带着剩余对象返回,等在途归还的等待同样提前结束。没保存成功的对象
// 随进程退出丢失,最终事件(RetryForced)的 Report.Failed 是丢失名单。
func (f *shutdown) Force() { f.force.Store(true) }

// errString 终态原因的字符串形(成功为空)
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// retryable 是否启用停服释放的重试(Options.FlushRetryInterval > 0)
func retryable() bool { return Options.FlushRetryInterval > 0 }

// retry 释放失败后的重试循环(停服专用)。first 里仍有没释放的对象时,
// 每隔 Options.FlushRetryInterval 对仍在管理器里的对象再释放一轮,直到全部释放。
//
// 🔴 不设时限。数据库没恢复就一直等——卡住=要排查的信号,不是要绕过的障碍;
// 每轮失败留一行汇总(剩余数与原因),运维工具据此知道为什么退不出去,由人经
// Force 收尾。数据库短暂断开因此不再丢玩家数据;排在保存之后的停服步骤(宿主
// 自己的补写之类)也等到库恢复才轮到。
//
// Force 的语义:做完手上这一轮;标志落在轮间等待里就再起一轮;之后不再等待,
// 带着剩余对象返回。
//
// rd 非 nil(首轮保存)时每轮往它的进度流投一件;残扫传 nil,只能打日志。
// 每轮的结果不保留:返回的是最后一轮,failed 为零即全部释放,forced 为真即强制收尾。
func (f *shutdown) retry(first releaseResult, rd *round) releaseResult {
	r, round := first, first.round
	for r.failed > 0 {
		if f.force.Load() {
			r.forced = true
			return r
		}
		e := RetryEvent{State: RetryFail, Round: round, Remaining: r.failed, Error: r.top, Elapsed: f.sinceSave()}
		if rd != nil {
			rd.emit(e)
		}
		f.log(e)
		f.waitRetry(nil)
		round++
		r = releaseAll(collect(), true)
		r.round = round
	}
	return r
}

// waitRetry 轮间等待:最多睡满一个重试间隔。Force 提前唤醒;stop 非 nil 时它返回
// true 也提前结束(等在途归还用:归还了就不等满)
func (f *shutdown) waitRetry(stop func() bool) {
	interval := Options.FlushRetryInterval
	step := min(max(interval/10, 20*time.Millisecond), 200*time.Millisecond)
	for end := time.Now().Add(interval); time.Now().Before(end); {
		if f.force.Load() || stop != nil && stop() {
			return
		}
		time.Sleep(min(step, time.Until(end)))
	}
}

// waitInflight 等在途占用归还(取消信号已发出,业务自己收尾):首轮保存超时之后
// 由 sweep 调用。只打汇总行、不投进度流——不在首轮保存的协程里,而进度流只由
// 那个协程写。
//
// 不设上界,但开着重试时每个间隔打一行汇总:运维据此知道进程是在等在途请求、
// 等了多久。归还即返回(不等满当前间隔);强制收尾不等,直接返回——还持着锁的
// 对象由随后的释放轮记为未释放。返回打过的汇总行数。
func (f *shutdown) waitInflight() (rounds int) {
	for n := f.occupied.Load(); n > 0 && !f.force.Load(); n = f.occupied.Load() {
		if !retryable() {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		rounds++
		f.log(RetryEvent{State: RetryBusy, Round: rounds, Remaining: int(n), Error: ErrInFlight, Elapsed: f.sinceSave()})
		f.waitRetry(func() bool { return f.occupied.Load() <= 0 })
	}
	return rounds
}

// emit 往本轮进度流投一件。🔴 只在首轮保存的协程里调用。永不等待:满了先取走最旧的
// 一件——停服保存不能依赖有没有人读,读者没起、卡住、崩了都不能让保存停摆;
// 单生产者,取走一件后必有空位,最终事件一定排在最后
func (r *round) emit(e RetryEvent) {
	select {
	case r.progress <- e:
	default:
		select {
		case <-r.progress:
		default:
		}
		r.progress <- e
	}
}

// log 打一轮的汇总行
func (f *shutdown) log(e RetryEvent) {
	logger.Alert("玩家停服保存重试:%s", e.line())
}

// sinceSave 自停服保存流程起点经过的时间
func (f *shutdown) sinceSave() time.Duration {
	if at := f.saveAt.Load(); at > 0 {
		return times.Now().Sub(time.Unix(0, at))
	}
	return 0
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
