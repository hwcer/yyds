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
// Shutdown:停服保存的编排对象
// ============================================================================
//
// 停服正确性由信号内建语序保证(EventTypStopping→保存 先于 scc.Cancel);本对象为
// 停服保存新增的全部状态——占用计数、关服权限、首次保存报告、进度流、强制收尾
// 标志,以及可选的运维前置准备(Prepare)——统一挂在这一个实例上。

// Shutdown 全局唯一实例
var Shutdown = shutdown{}

// progressCap 进度流容量。每轮一件、默认 5 秒一轮,这是 8 分多钟的余量;满了丢最旧
const progressCap = 100

func init() {
	//丢写计数的权威侧在 cosmo(settleFailures 剔除确定性失败时累计),框架侧
	//默认直连;宿主换持久层时直接覆盖本字段即可(退出自检行的计数走
	//ShutdownCheck 回调,与本处互不相关)
	Shutdown.Unresolved = cosmo.Unresolved
	Shutdown.done = make(chan struct{})
	Shutdown.progress = make(chan RetryEvent, progressCap)
}

type shutdown struct {
	//occupied 在途占用计数:访问、批量锁(含排队)和后台任务先登记再判断阶段,
	//通过检查的调用一定已经计入,Stopping 后的调用在触碰玩家前返回
	occupied atomic.Int64
	//closing 关服权限:Start 对它做 CAS,首个调用者拿到权限,一轮一次、不复位。
	//它同时是门——置位后请求(Serviceable)和新的后台任务轮次(occupy)一律拒绝,
	//已获准的在途操作照常做完
	closing atomic.Bool
	//report 首次保存报告。atomic 发布:Store 之前的写入对 Load 侧全部可见,
	//读侧(CheckShutdown/sweep)零锁。保存异常中止时为 nil
	report atomic.Pointer[FlushReport]
	//final 首轮保存的最终事件(进度流关闭前的最后一件),sweep 据此判断是否已强制收尾
	final atomic.Pointer[RetryEvent]
	//done 首轮保存结束时关闭,不论成败、是否强制。包内等待用(Prepare 的 worker、
	//sweep);不经对外接口——没拿到权限的调用者不等、不拿结果
	done chan struct{}
	//progress 进度流:首轮保存每轮结束投一件,结束前投最终事件然后关闭。
	//🔴 只由首轮保存的协程写:投递和关闭在同一个协程,不会向已关闭的通道发送
	progress chan RetryEvent
	//state Prepare 的状态机(Idle→Working→Ready|Failed,一轮一次);离开 Idle 即
	//准备门(单向)——后台任务(occupy)不再开新轮次。result 为终态报告,
	//先 Store 再迁终态
	state  atomic.Int32
	result atomic.Pointer[ShutdownReport]
	//force 强制收尾标志(首轮保存期间置位才有意义):重试循环见到它就只做完
	//手上这一轮——落在轮间等待里则再起一轮——然后不再等待、带着剩余对象返回;
	//等在途归还的等待同样提前结束。只置位不复位,置位入口由调用方决定
	force atomic.Bool
	//saveAt 停服保存流程的起点(unix 纳秒,只记第一次:准备流程先等在途再保存,
	//elapsed 从最早的那一步起算),事件与汇总行的 elapsed 从这里起算
	saveAt atomic.Int64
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
func (f *shutdown) Occupied() int64 {
	return f.occupied.Load()
}

// occupy 占用一个在途名额:先登记再过门(已发起停服保存、准备门已关或 Stopping 后拒绝)。
// 顺序不能反——先查门再登记的话,查完到登记之间有条缝,保存恰好在缝里完成快照。
// 批量锁不走这里:newBatch 内部有自己的登记(含排队段,门查 Available,分层语义)。
func (f *shutdown) occupy() bool {
	f.occupied.Add(1)
	if f.closing.Load() || f.state.Load() != PrepareIdle || !phase.Available() {
		f.occupied.Add(-1)
		return false
	}
	return true
}

// Go 带停服门的后台任务:独立协程执行 fn,保存等它收尾后才快照释放。
// 返回 false = 未获准(门已关),任务不会执行——这是**唯一**需要调用方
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

// Ticker 带停服门的轮次任务:每轮单独登记,等待间隔不占占用;门关后轮次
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

// Start 发起停服保存,一轮一次:关门,另起协程保存,返回进度流。
//
// 关服权限:对关门标志做 CAS,首个调用者拿到权限 (progress, true),其余调用者
// 返回 (nil, false)——不等、不读流、不拿结果。正常只会发起一次,谁来发起都行:
// 信号路径上是 EventTypStopping 的监听器,脚本路径上是运维那一侧。
//
// 权限持有者自己保存和处理这条流:每轮结束投一件 RetryEvent,首轮保存结束时投
// 最终事件(带 Report)并关闭。最后一件看结果:
//
//	RetrySuccess  全部释放
//	RetryForced   强制收尾,没保存的对象在 Report.Failed
//	RetryFail     没存完就不再重试(重试间隔为零),余下的交给退出前的残扫
//	RetryBusy     等在途归还超时或被强制截断,让位给退出前的残扫
//
// RetryFail / RetryBusy 之后残扫只能看日志和退出自检行:残扫在 scc.Cancel 之后,
// 那时这条流已经关闭。
//
// 调用方不被阻塞:保存跑在另一个协程里,投递永不等待,读不读、何时读由调用方定。
// 只能有一个读者——通道里的东西取走即没。保存异常中止时报告留空、堆栈进告警,
// 退出自检按「缺少首次报告」报 fail。
func (f *shutdown) Start() (<-chan RetryEvent, bool) {
	if !f.closing.CompareAndSwap(false, true) {
		return nil, false
	}
	go f.run()
	return f.progress, true
}

// run 首轮保存的协程:保存、发布报告、投最终事件、关闭进度流、放行包内的等待者。
// 不用 scc 起它:daemon 的残扫发生在 scc.Cancel 之后,那时不能依赖 scc 起协程
func (f *shutdown) run() {
	defer close(f.done)
	defer close(f.progress)
	defer func() {
		if e := recover(); e != nil {
			logger.Alert("玩家停服保存异常中止:%v\n%s", e, debug.Stack())
		}
	}()
	f.report.Store(f.save())
}

// save 首轮保存的执行体:等在途、释放、重试,直到全部释放或让位;结束时投最终事件
func (f *shutdown) save() (r *FlushReport) {
	start := times.Now()
	f.saveAt.CompareAndSwap(0, start.UnixNano())
	r = &FlushReport{}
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
				r.Occupied = f.occupied.Load()
				break wait
			case <-tick.C:
				//强制收尾:不再等在途归还,记下当前占用交给兜底残扫
				if f.force.Load() {
					r.Occupied = f.occupied.Load()
					break wait
				}
				n = f.occupied.Load()
			}
		}
	}

	if manage == nil {
		// 无玩家容器的进程也要等待已登记的后台任务。
	} else if r.Occupied > 0 {
		// 批量锁可能仍在排队，跨玩家操作也可能临时让锁。此时不能靠锁是否空闲
		// 判定玩家可卸载，更不能阻塞在等取消信号的持锁者上。取消后由 sweep 补存。
		manage.Range(func(_ string, p *player.Player) bool {
			r.Total++
			r.record(p, "在途超时，待补存")
			return true
		})
		e.State, e.Error = RetryBusy, ErrInFlight
	} else {
		rel := collect()
		r.Total = len(rel)
		res := releaseAll(rel, false)
		if res.failed > 0 && retryable() {
			res = f.retry(res, true)
		}
		for _, p := range rel {
			if atomic.LoadInt32(&p.Status) == player.StatusReleased {
				r.Released++
			} else {
				r.record(p, "未释放")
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
	r.Remaining = r.Total - r.Released
	r.Elapsed = times.Now().Sub(start)
	logger.Alert("玩家停服保存:total=%d released=%d remaining=%d locked=%d failed=%d occupied=%d elapsed=%v",
		r.Total, r.Released, r.Remaining, r.Locked, len(r.Failed), r.Occupied, r.Elapsed)

	//busy 还没起轮:remaining 记在途占用数(等的就是它),与等在途归还的汇总行同义;
	//没释放的对象数在 Report.Remaining
	if e.State == RetryBusy {
		e.Remaining = int(r.Occupied)
	} else {
		e.Remaining = r.Remaining
	}
	e.Elapsed, e.Report = f.sinceSave(), r
	f.final.Store(&e)
	f.emit(e)
	//首轮一次全放掉的,汇总行已经说明结果,不再多打一行
	if e.State != RetrySuccess || e.Round > 1 {
		f.log(e)
	}
	return r
}

// Force 置位强制收尾:保存不再等待——做完手上这一轮释放(落在轮间等待里则
// 再起一轮)后,带着剩余对象返回,等在途归还的等待同样提前结束。没保存成功的对象
// 随进程退出丢失,最终事件(RetryForced)的 Report.Failed 是丢失名单。
func (f *shutdown) Force() { f.force.Store(true) }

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
// emit 为真时每轮往进度流投一件(首轮保存);残扫在流关闭之后,只能打日志。
// 每轮的结果不保留:返回的是最后一轮,failed 为零即全部释放,forced 为真即强制收尾。
func (f *shutdown) retry(first releaseResult, emit bool) releaseResult {
	r, round := first, first.round
	for r.failed > 0 {
		if f.force.Load() {
			r.forced = true
			return r
		}
		e := RetryEvent{State: RetryFail, Round: round, Remaining: r.failed, Error: r.top, Elapsed: f.sinceSave()}
		if emit {
			f.emit(e)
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
// 由 sweep 调用,停服准备的开头也用它。只打汇总行、不投进度流——两处都不在首轮
// 保存的协程里,而进度流只由那个协程写。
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

// emit 往进度流投一件。🔴 只在首轮保存的协程里调用。永不等待:满了先取走最旧的
// 一件——停服保存不能依赖有没有人读,读者没起、卡住、崩了都不能让保存停摆;
// 单生产者,取走一件后必有空位,最终事件一定排在最后
func (f *shutdown) emit(e RetryEvent) {
	select {
	case f.progress <- e:
	default:
		select {
		case <-f.progress:
		default:
		}
		f.progress <- e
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

// Ready 已达就绪终态(便捷查询;报告与失败原因经 Prepare 的返回值取)
func (f *shutdown) Ready() bool { return f.state.Load() == PrepareReady }

// State 当前准备轮状态,取值 PrepareIdle/PrepareWorking/PrepareReady/PrepareFailed
func (f *shutdown) State() int32 { return f.state.Load() }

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
func (f *shutdown) Prepare(maintain bool) (ShutdownReport, bool) {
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

// worker 准备主体(独立协程,全程锁外):等在途→首轮保存→核对循环→终态发布。
// 异常退出也必须发布失败终态——轮询侧不能永远等不到结果。
func (f *shutdown) worker() {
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
	// 信号,不是要绕过的障碍(不强杀);开着重试时每个间隔打一行汇总,强制收尾则不等
	f.saveAt.CompareAndSwap(0, times.Now().UnixNano())
	f.waitInflight()

	//② 首轮保存:与信号路径共用同一份关服权限——先到者发起,后到者等它结束。
	//有对象没释放就在里面按间隔一直重试,直到全部释放或强制收尾(见 retry)。
	//本协程在包内,没拿到权限也照旧等首轮结束,不走对外接口
	f.Start()
	<-f.done

	//③ 核对循环(采样式,不重放保存):残留→主动清欠账(维护期间玩家请求被拒,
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
		//强制收尾:运维不等了(保存已因强制收尾,或在途没归还就收尾)。带着剩余
		//对象发布失败终态——轮询侧不能永远等不到结果
		if f.force.Load() {
			s.Reason = RetryForced.String()
			r = s
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// publish 终态发布:先存报告再迁终态,顺序不能反——轮询侧见终态时
// 报告必已就位(原子 Store 先于状态 CAS)。
func (f *shutdown) publish(r ShutdownReport) {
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
func (f *shutdown) Settle() (failed int) {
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
