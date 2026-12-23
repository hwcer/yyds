package players

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"

	"github.com/hwcer/cosgo/scc"
	"github.com/hwcer/logger"
	"github.com/hwcer/yyds/players/player"
)

// ============================================================================
// 状态迁移执行池:daemon 只扫描收集,所有会抢玩家锁的动作都在这里跑
// ============================================================================
//
// daemon 是**单协程**,而三种迁移都要抢玩家锁,并且都可能很慢:
//
//	disconnect / offline  持锁 Emit 业务事件(离线结算之类,快慢由业务决定)
//	released              持锁 Reset + Unload,而 Unload 里是一次真实的 BulkWrite 落库
//
// 串行跑的话,一次退潮 N 个玩家就是 N 次「等锁 + DB 往返」首尾相接,daemon 的扫描周期直接被
// 最慢的那个玩家决定 —— 心跳判定、掉线判定、回收判定全部顺延。所以 daemon 只负责判断
// "谁该迁移到哪个状态",迁移动作本身丢进这里。
//
// 三条性质让这件事是安全的,缺一条都不能这么改:
//
//	CAS 守卫  disconnect / offline / released 第一件事都是 CAS 翻状态,重复投递是空操作
//	互不相干  玩家之间彼此独立,谁先谁后不影响结果
//	可重试    没投出去、或者执行失败的,状态不变,下一个 tick 的扫描会重新收集到

// migrateQueue 队列长度。满了就**放弃投递**而不是阻塞 daemon —— 阻塞就违背了本池存在的意义。
// 丢掉的任务不会丢状态:那些玩家的状态没变,下一个 tick 会重新收集到同一批人。
// 所以它只是突发吸收能力,不需要做成配置项;真正该调的是并发度 Options.MigrateWorker。
const migrateQueue = 1024

var migrate chan *migrateTask

// migrateWaitGroup 用来等执行池排空退出,见 migrateWait
var migrateWaitGroup sync.WaitGroup

// migrateWorker 并发度,零值兜底成 4。见 Options.MigrateWorker
func migrateWorker() int {
	if n := Options.MigrateWorker; n > 0 {
		return n
	}
	return 4
}

// migrateStart 由 daemon 在进入扫描循环之前调用一次
func migrateStart() {
	migrate = make(chan *migrateTask, migrateQueue)
	for i := 0; i < migrateWorker(); i++ {
		migrateWaitGroup.Add(1) //必须在 CGO 之前 Add,否则 migrateWait 可能看到计数 0 提前返回
		scc.CGO(migrateProcess)
	}
}

// migrateWait 等执行池把队列里剩下的任务全部做完并退出
//
// 停服流程必须先等这一步:那批任务正持着玩家锁在补下线事件、在落库,不等的话 shutdown 的
// 全量释放会跟它们抢同一批玩家 —— CAS 保证不会重复释放,但"未能释放"的计数会把
// 「正被执行池释放中」的人算成失败,停服日志就不可信了。
//
// 没起过 daemon(单元测试 / 无玩家容器的服务)时计数为 0,立即返回。
func migrateWait() {
	migrateWaitGroup.Wait()
}

// migrateFunc 单个迁移动作的锁内执行体（调用方须持有玩家锁）。
// 各动作内置 CAS 幂等守卫,重复投递是空操作。
type migrateFunc func(p *player.Player)

// migrateTask 每玩家一个任务包：worker 同一 tick 可能给同一玩家判定出多个动作
//（状态迁移 + 异步事件处理）,分头投递会反复抢玩家锁——收拢为一包,一次锁内顺序
// 执行（动作次序=收集次序：先状态迁移后异步）。
// released 的 manage.Delete 也在锁内直接做:全库不存在「持管理器锁等玩家锁」的路径
//（worker/shutdown 扫描只收集、get/batch 先快照后锁）,它与其他「玩家锁→管理器写锁」
// 路径同向串行,不成环。
type migrateTask struct {
	p       *player.Player
	handles []migrateFunc
}

// run 自带 recover:一个任务的 panic 不能带走执行池的 worker 协程,剩下的玩家
// 从此没人迁移。按任务隔离,一个坏玩家只影响他自己（panic 时状态不会是终态,
// 下个 tick 的扫描会重新收集到,自愈）。
// 返回 false 表示没拿到玩家锁、动作没有执行(只在强制结束时出现,见 lockRelease)。
func (t *migrateTask) run() bool {
	defer func() {
		if e := recover(); e != nil {
			logger.Debug("Players migrate error:%v \n %v", e, string(debug.Stack()))
		}
	}()
	p := t.p
	if !lockRelease(p) {
		return false
	}
	defer p.Unlock() //🔴 必须 defer:handle panic 会跳过语句级 Unlock,泄锁 = 该玩家从此死锁
	for _, h := range t.handles {
		h(p)
	}
	return true
}

// runLocked 就地构造任务包加锁执行（shutdown 级联补下线事件用——一次锁内完成
// 多个动作,自带 recover;与 worker 投池路径共用同一套锁内执行体）。
// 返回 false 表示没拿到锁、动作没有执行(强制结束时在途请求还持着它)。
func runLocked(p *player.Player, handles ...migrateFunc) bool {
	return (&migrateTask{p: p, handles: handles}).run()
}

// lockRelease 停服释放路径的加锁,拿到返回 true。
//
// 强制结束时不等锁:锁还在在途请求手里的对象这一轮放不掉,记为未释放即可——
// 等它就违背了「强制」,一个卡死的请求(库里没有超时的调用之类)就能让进程退不出去。
// 其余情况照常等。
func lockRelease(p *player.Player) bool {
	if Shutdown.force.Load() {
		return p.TryLock()
	}
	p.Lock()
	return true
}

// migratePost 非阻塞投递;队列满返回 false,调用方只需记一笔,下个 tick 自然重来
func migratePost(t *migrateTask) bool {
	if migrate == nil {
		return false //没起 daemon(单元测试 / 无玩家容器的服务)
	}
	//从扫描交给执行池的任务跨越了 worker 返回点，必须在入队前独立登记。
	Shutdown.occupied.Add(1)
	select {
	case migrate <- t:
		return true
	default:
		Shutdown.occupied.Add(-1)
		return false
	}
}

// runQueued 与 migratePost 配对。同步执行的补下线和 releaseAll 不经过队列。
func (t *migrateTask) runQueued() {
	defer Shutdown.occupied.Add(-1)
	t.run()
}

// migrateDrain 排空队列并就地执行,**停服专用**,必须在 migrateWait 之后调用
//
// 🔴 有了 migrateProcess 的排空为什么还要它:daemon 与执行池共用同一个 ctx。ctx 触发时
// daemon 可能正好在 worker() 里投递,而池的 worker 已经排空退出了 —— 那批任务谁都不会碰,
// 而且悄无声息。
//
// shutdown 的全量释放本身是它们的超集(数据不会丢),但把「队列里的任务要么被池执行、
// 要么被 shutdown 执行」做成结构保证,比依赖那层超集关系更稳:欠着的下线事件也一并补上了。
//
// migrate 为 nil(没起过 daemon)时 select 直接走 default 返回,不会阻塞。
func migrateDrain() {
	for {
		select {
		case t := <-migrate:
			t.runQueued()
		default:
			return
		}
	}
}

func migrateProcess(ctx context.Context) {
	defer migrateWaitGroup.Done()
	for {
		select {
		case t := <-migrate:
			t.runQueued()
		case <-ctx.Done():
			//🔴 收到停服信号**不能直接退**:队列里排着的都是已经判定过、正等着执行的状态迁移 ——
			//disconnect/offline 欠着业务的下线事件(离线结算之类),released 欠着一次 BulkWrite。
			//直接 return 等于把这些连同数据一起丢掉,而且悄无声息。排空再退。
			//
			//能排空是有前提的,三条缺一不可:daemon 与本池共用同一个 ctx,它退出后不再投新任务;
			//任务本身不会派生新任务;队列有界。所以队列只减不增,这个循环必然终止。
			migrateDrain()
			return
		}
	}
}

// releaseResult 一轮释放的结果。每轮重新统计,不保留上一轮的
type releaseResult struct {
	total  int
	failed int   //这一轮之后仍未释放的对象数
	top    error //未释放对象里出现最多的原因(次数相同取文字序最小的);全部释放时为 nil
	round  int   //这是第几轮,首轮为 1
	forced bool  //强制收尾:之后不再等待
}

// releaseReason 一种原因在一轮里的出现次数
type releaseReason struct {
	n   int
	err error
}

// releaseAll 并行释放并等到全部完成。**停服专用**
//
// 不能借用上面那个执行池:它由 daemon 的退出触发,此时 scc 的 ctx 已经 Done,
// 池里的 worker 正在退出甚至已经退出,投进去的任务没人保证会被执行。
// 而停服的要求是"全部落库",所以这里自己起协程并等齐。
//
// quiet=false 时逐玩家打失败日志(首轮,明细在这里);true 时不打(重试轮:
// 每轮一行汇总,不随人数与轮数刷屏)。panic 也算失败:那个玩家的数据没保存成功,得计进去。
func releaseAll(dict []*player.Player, quiet bool) (r releaseResult) {
	r.total, r.round = len(dict), 1
	if len(dict) == 0 {
		return
	}
	n := min(migrateWorker(), len(dict))
	c := make(chan *player.Player)
	fails := make([]int, n)
	reasons := make([]map[string]*releaseReason, n)
	var wg sync.WaitGroup
	for i := range n {
		reasons[i] = map[string]*releaseReason{}
		wg.Go(func() {
			for p := range c {
				err := releaseOne(p)
				if atomic.LoadInt32(&p.Status) == player.StatusReleased {
					continue
				}
				fails[i]++
				if !quiet {
					logger.Alert("Players.release uid:%v,err:%v", p.Uid(), err)
				}
				k := releaseText(err)
				if v, ok := reasons[i][k]; ok {
					v.n++
				} else {
					reasons[i][k] = &releaseReason{n: 1, err: err}
				}
			}
		})
	}
	for _, p := range dict {
		c <- p
	}
	close(c)
	wg.Wait()
	merged := map[string]*releaseReason{}
	for i := range n {
		r.failed += fails[i]
		for k, v := range reasons[i] {
			if m, ok := merged[k]; ok {
				m.n += v.n
			} else {
				merged[k] = &releaseReason{n: v.n, err: v.err}
			}
		}
	}
	//取出现最多的原因;次数相同取文字序最小的,与 map 的遍历顺序无关
	var top *releaseReason
	for _, v := range merged {
		if top == nil || v.n > top.n || v.n == top.n && releaseText(v.err) < releaseText(top.err) {
			top = v
		}
	}
	if top != nil {
		r.top = top.err
	}
	return
}

// releaseText 原因的归类键:错误原文
func releaseText(err error) string {
	if err == nil {
		return ErrNotReleasable.Error()
	}
	return err.Error()
}

// ErrInFlight 强制收尾时玩家锁还在在途请求手里,这一轮没等它
var ErrInFlight = errors.New("在途请求未归还")

// ErrNotReleasable 玩家当前的状态不允许释放(加载中等,等状态迁移);包装后带状态名
var ErrNotReleasable = errors.New("状态不允许释放")

// releaseOne releaseAll 的单个执行体:持锁释放。没释放的对象一律回原因——写失败回
// 原始错误,状态不允许释放回包装后的 ErrNotReleasable。panic 也收成原因,
// 栈打 Debug 留给排查。强制收尾时不等锁,见 lockRelease。
func releaseOne(p *player.Player) (err error) {
	defer func() {
		if e := recover(); e != nil {
			err = fmt.Errorf("panic: %v", e)
			logger.Debug("Players.release panic uid:%v\n%v", p.Uid(), debug.Stack())
		}
	}()
	if !lockRelease(p) {
		return ErrInFlight
	}
	defer p.Unlock()
	if err := releasedErr(p); err != nil {
		return err
	}
	if status := atomic.LoadInt32(&p.Status); status != player.StatusReleased {
		return fmt.Errorf("%w: status=%s", ErrNotReleasable, player.StatusName(status))
	}
	return nil
}
