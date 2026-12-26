package players

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hwcer/cosgo"
	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/scc"
	"github.com/hwcer/logger"
	"github.com/hwcer/yyds/players/player"
)

// ============================================================================
// Shutdown:停服调度器——只负责调度,不持有任何业务/数据状态
// ============================================================================
//
// 职责边界(2026-12-24 定):
//
//	玩家数据    保存失败时,未完成的数据库操作放在 Player 自己身上(Updater 的
//	            残留队列),本模块只遍历并调用 flush(player),不感知欠账细节
//	后台脚本    业务层经 Go/Ticker 启动的脚本统称结算脚本——Flush 开始时统一取消
//	            并等它们收尾,超时则本轮失败,不开始保存玩家
//
// 运维保存失败后通过 Reset 再次 Flush。系统停服失败后由下一次模块关闭重试。
// 只有 None 可以注册脚本，Success 后不可 Reset。
//
// 运维表面经根包 yyds.Shutdown 统一暴露(gomcp 六工具一一对应):
//
//	Flush()     拉闸+保存:状态离开 None 即关门,只处理数据不关进程
//	Occupied.Get()  查询在途玩家数据操作数
//	Progress()  排空检查:即 Status
//	Close()     关闭服务器:只接受 Success
//	Force()     立即以退出码 1 终止进程
//	Reset()     失败后复位,允许再 Flush

// Shutdown 全局唯一实例(指针:根包别名共享同一实例,值拷贝会分家 atomics)
var Shutdown = &shutdown{scc: scc.New(scc.Default.Context)}

type ShutdownStatus int32

const (
	ShutdownStatusNone     ShutdownStatus = iota //正常运行:唯一可注册后台脚本的态
	ShutdownStatusReset                          //失败后复位:允许再 Flush;不能装作 None——脚本可能已经结束,服务器无法回到正常运行状态
	ShutdownStatusFlushing                       //保存进行中
	ShutdownStatusFailed                         //本轮失败，运维可复位，系统停服等待下一次关闭
	ShutdownStatusSuccess                        //保存成功:不允许 Reset,依赖 shutdown 的协程已关闭
)

// String 状态词(小写),日志与 gomcp 回包取自这里
func (s ShutdownStatus) String() string {
	switch s {
	case ShutdownStatusNone:
		return "none"
	case ShutdownStatusReset:
		return "reset"
	case ShutdownStatusFlushing:
		return "flushing"
	case ShutdownStatusFailed:
		return "failed"
	case ShutdownStatusSuccess:
		return "success"
	}
	return "unknown"
}

// occupied 统计在途玩家数据操作。准入检查前登记，清理完成后归还，嵌套操作独立计数。
type occupied struct {
	n atomic.Int64
}

func (o *occupied) Get() int64 { return o.n.Load() }
func (o *occupied) Add()       { o.n.Add(1) }
func (o *occupied) Sub()       { o.n.Add(-1) }

type shutdown struct {
	Occupied occupied

	//mu 保护脚本准入与登记、状态写入和本轮完成信号。Status 供请求入口无锁读取。
	mu      sync.Mutex
	status  atomic.Int32
	current <-chan struct{}
	//scc 结算脚本组:业务层经 Go/Ticker 启动的脚本全部登记在这一个组里。
	//Flush 先 Cancel 再等它收尾,等不齐即失败
	scc         *scc.SCC
	scriptsDone <-chan struct{} // 关门后不再注册脚本，所有保存轮次复用同一个等待信号
	//report 当前 Flush 最近一次完成的保存报告，发布后只读。
	report atomic.Pointer[FlushReport]
}

// Healthy 是否活的好好的:正常运行(不在任何停服流程中)。名字避开 Available——
// phase.Available(进程服务窗口)与 players.Available()(玩家访问闸)各自另有语义
func (f *shutdown) Healthy() bool {
	return phase.Available() && f.Status() == ShutdownStatusNone
}

// Go 启动结算脚本(带停服门):独立协程执行 fn。返回 false = 未获准(已进入停服
// 流程),脚本不会执行。这是业务后台脚本的**推荐入口**——Flush 开始时会统一取消
// 并等齐本组脚本。ctx 被取消时 fn 必须尽快返回,否则耗尽 FlushTimeout 会导致
// 本轮失败。panic 由 scc 上报。
func (f *shutdown) Go(fn func(context.Context)) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.Healthy() {
		return false
	}
	f.scc.SGO(fn)
	return true
}

// Ticker 每 interval 执行一轮。停服后拒绝注册，返回可安全调用的空取消函数。
// 已注册的脚本在停服后跳过新轮次。
func (f *shutdown) Ticker(interval time.Duration, fn func(context.Context)) context.CancelFunc {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.Healthy() {
		return func() {}
	}
	return f.scc.Ticker(interval, func(ctx context.Context) {
		if !f.Healthy() {
			return
		}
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
	Total     int           //本轮遍历时在册玩家对象数，包含离线缓存和待重试玩家
	Released  int           //成功释放(状态已到 Released)
	Failed    []FlushFailed //本次未释放的玩家 UID 及原因，含超时未调度的玩家
	Remaining int           //本轮未释放的对象数,包含 Locked
	Locked    int           //未释放对象中处于 Loading 的数量
	Elapsed   time.Duration
}

// flushTimeout 本轮调度预算(含脚本和请求收尾与全部重试),默认 30 秒
func (f *shutdown) flushTimeout() time.Duration {
	if t := Options.FlushTimeout; t > 0 {
		return t
	}
	return 30 * time.Second
}

// retryInterval 重试轮间隔,默认 5 秒
func (f *shutdown) retryInterval() time.Duration {
	if t := Options.FlushRetryInterval; t > 0 {
		return t
	}
	return 5 * time.Second
}

// Flush 仅在 None 或 Reset 时发起一轮运维保存。本轮结束时关闭返回的通道。
// 运维保存失败后须先 Reset，系统停服期间的重试由 Module.Close 负责。
func (f *shutdown) Flush() (<-chan struct{}, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if status := f.Status(); status != ShutdownStatusNone && status != ShutdownStatusReset {
		return nil, false
	}
	return f.flushLocked(), true
}

// flushLocked 在持有 mu 且没有其他轮次执行时启动保存，每轮独立计算超时。
func (f *shutdown) flushLocked() <-chan struct{} {
	done := make(chan struct{})
	f.current = done
	f.report.Store(nil)
	// Go/Ticker 已在同一把锁下完成等待组登记，关门后才能开始 Cancel 和 Wait。
	f.status.Store(int32(ShutdownStatusFlushing))
	go f.work(done, time.Now())
	return done
}

// OnStopping 由 Module.Close 调用。每次只发起或等待一轮保存，失败交给 cosgo 等待重试。
func (f *shutdown) OnStopping() error {
	f.mu.Lock()
	switch f.Status() {
	case ShutdownStatusSuccess:
		f.mu.Unlock()
		return nil
	case ShutdownStatusNone, ShutdownStatusReset, ShutdownStatusFailed:
		f.flushLocked()
	}
	done := f.current
	f.mu.Unlock()
	<-done
	if f.Status() != ShutdownStatusSuccess {
		return fmt.Errorf("玩家停服保存失败，状态 %v", f.Status())
	}
	return nil
}

// 保存轮次串行执行。脚本长期未退出时，避免每轮超时都留下一个等待协程。
func (f *shutdown) waitScripts(deadline time.Time) bool {
	if f.scriptsDone == nil {
		f.scc.Cancel()
		done := make(chan struct{})
		f.scriptsDone = done
		go func() {
			_ = f.scc.Wait(0)
			close(done)
		}()
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-f.scriptsDone:
		return true
	case <-timer.C:
		return false
	}
}

// waitOccupied 只在停服且仍有在途玩家数据操作时轮询。
func (f *shutdown) waitOccupied(deadline time.Time) bool {
	if f.Occupied.Get() == 0 {
		return true
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			return false
		case <-tick.C:
			if f.Occupied.Get() == 0 {
				return true
			}
		}
	}
}

// work 整轮共用同一截止时间。超时停止调度，已开始的保存仍要等齐，
// 以免 Reset 后的新一轮与上一轮并发写入同一个玩家。
func (f *shutdown) work(done chan<- struct{}, start time.Time) {
	defer close(done)
	defer func() {
		if e := recover(); e != nil {
			logger.Alert("玩家停服保存异常中止:%v\n%s", e, debug.Stack())
			f.finish(ShutdownStatusFailed)
		}
	}()
	timeout := f.flushTimeout()
	deadline := start.Add(timeout)
	if !f.waitScripts(deadline) {
		logger.Alert("停服等待结算脚本超时(%v),本轮未保存玩家", timeout)
		f.finish(ShutdownStatusFailed)
		return
	}

	// 等已准入的玩家数据操作全部收尾后再取玩家快照。
	if !f.waitOccupied(deadline) {
		logger.Alert("停服等待玩家数据操作超时(%v),occupied=%d,本轮未保存玩家", timeout, f.Occupied.Get())
		f.finish(ShutdownStatusFailed)
		return
	}

	interval := f.retryInterval()
	for time.Now().Before(deadline) {
		if f.save(deadline) == nil {
			f.finish(ShutdownStatusSuccess)
			return
		}
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		time.Sleep(min(interval, left))
	}
	logger.Alert("玩家停服保存超时(%v),置为 failed", timeout)
	if rep := f.Report(); rep != nil {
		for _, v := range rep.Failed {
			logger.Alert("玩家停服保存失败 uid=%s reason=%s", v.Uid, v.Reason)
		}
	}
	f.finish(ShutdownStatusFailed)
}

// finish 只在本轮保存结束时发布终态，等待脚本和写库期间不持锁。
func (f *shutdown) finish(status ShutdownStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status.Store(int32(status))
}

// save 按当前快照尝试一次保存。未释放的玩家留在管理器中，供下次遍历。
func (f *shutdown) save(deadline time.Time) (err error) {
	start := time.Now()
	defer func() {
		if e := recover(); e != nil {
			err = fmt.Errorf("玩家停服保存异常中止:%v\n%s", e, debug.Stack())
			logger.Alert("停服保存失败:%v", err)
		}
	}()

	rep := &FlushReport{}
	var rel []*player.Player
	if manage != nil {
		manage.Range(func(_ string, p *player.Player) bool {
			rel = append(rel, p)
			return true
		})
	}
	rep.Total = len(rel)
	rep.Released, rep.Locked, rep.Failed = flushAll(rel, deadline)
	rep.Remaining = rep.Total - rep.Released
	rep.Elapsed = time.Since(start)
	f.report.Store(rep)
	logger.Alert("玩家停服保存:total=%d released=%d remaining=%d locked=%d failed=%d elapsed=%v",
		rep.Total, rep.Released, rep.Remaining, rep.Locked, len(rep.Failed), rep.Elapsed)
	if rep.Remaining > 0 {
		return fmt.Errorf("%d 个玩家未释放", rep.Remaining)
	}
	return nil
}

// flushAll 以独立的执行池并行保存玩家，不依赖后台队列。
// 只在截止前领取新玩家，已领取的要做完。
// 返回成功数、仍在加载中的数量和失败明细（含超时未领取的玩家）。
func flushAll(dict []*player.Player, deadline time.Time) (released, locked int, failed []FlushFailed) {
	if len(dict) == 0 {
		return
	}
	n := min(backgroundWorkers(), len(dict))
	next := 0
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			for {
				mu.Lock()
				if next == len(dict) || !time.Now().Before(deadline) {
					mu.Unlock()
					return
				}
				p := dict[next]
				next++
				mu.Unlock()

				err := flush(p)
				mu.Lock()
				// flush 已在玩家锁内判定结果。解锁后 daemon 可能正在释放，临时置为 Released。
				if err == nil {
					released++
				} else {
					if atomic.LoadInt32(&p.Status) == player.StatusLocked {
						locked++
					}
					failed = append(failed, FlushFailed{Uid: p.Uid(), Reason: err.Error()})
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	for _, p := range dict[next:] {
		if atomic.LoadInt32(&p.Status) == player.StatusLocked {
			locked++
		}
		failed = append(failed, FlushFailed{Uid: p.Uid(), Reason: "停服保存超时，未调度"})
	}
	return
}

// flush 由停服执行池直接调度，不等待后台队列，也不受其去重登记影响。
func flush(p *player.Player) error {
	task := backgroundWithPlayer(p, disconnect, offline, flushInbox)
	task.check = checkStopping
	task.finish = released
	task.stopping = true
	return task.Submit()
}

func checkStopping(task *background) error {
	p := task.p
	status := atomic.LoadInt32(&p.Status)
	switch status {
	case player.StatusNone:
		atomic.CompareAndSwapInt32(&p.Status, player.StatusNone, player.StatusOffline)
	case player.StatusConnected, player.StatusDisconnect, player.StatusOffline, player.StatusTerminated, player.StatusReleased:
	default:
		return fmt.Errorf("%w: status=%s", ErrNotReleasable, player.StatusName(status))
	}
	return nil
}

// Reset 仅在进程进入 Stopping 前允许从 Failed 复位，再次尝试 Flush。
// 系统停服期间只能由下一次 Module.Close 重试。
func (f *shutdown) Reset() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !phase.Available() {
		return false
	}
	if f.Status() != ShutdownStatusFailed {
		return false
	}
	f.report.Store(nil)
	f.status.Store(int32(ShutdownStatusReset))
	return true
}

// Status 当前状态
func (f *shutdown) Status() ShutdownStatus {
	return ShutdownStatus(f.status.Load())
}

// Progress 等同 Status(运维排空检查:success 即排空)
func (f *shutdown) Progress() ShutdownStatus {
	return f.Status()
}

// Report 返回当前 Flush 最近一次完成的保存报告，调用方只读。
// 重试时覆盖上次报告。尚无已完成的保存或已 Reset 时返回 nil。
func (f *shutdown) Report() *FlushReport {
	return f.report.Load()
}

// Close 在玩家保存成功后异步发起关机，返回本次请求是否已受理。
func (f *shutdown) Close() bool {
	if f.Status() != ShutdownStatusSuccess {
		return false
	}
	return cosgo.Close()
}

// Force 立即终止进程，跳过停服保存、模块关闭和 defer，未保存的数据可能丢失。
func (f *shutdown) Force() {
	os.Exit(1)
}
