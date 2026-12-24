package players

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/players/player"
)

// 本文件钉停服释放的重试与进度流:有对象没释放就按间隔一直重试(不设时限),每轮往
// 进度流投一件;Shutdown.Force 强制收尾——做完手上这一轮(落在轮间等待则再起一轮)
// 后不再等待,在途请求手里的锁也不等。

// retryBulk 可控的假写入器:failUntil 为 -1 时一直失败,否则提交次数(从 1 起数)不超过
// 它时失败;hook 在每次提交时调用(用来把一轮卡在提交上)。
type retryBulk struct {
	nopBulk
	mu        sync.Mutex
	err       error
	failUntil int
	calls     int
	hook      func()
}

func (b *retryBulk) Submit() error {
	b.mu.Lock()
	b.calls++
	fail := b.failUntil < 0 || b.calls <= b.failUntil
	hook, err := b.hook, b.err
	b.mu.Unlock()
	if hook != nil {
		hook()
	}
	if fail {
		return err
	}
	return nil
}

func (b *retryBulk) Calls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func (b *retryBulk) setFailUntil(n int) {
	b.mu.Lock()
	b.failUntil = n
	b.mu.Unlock()
}

func (b *retryBulk) setHook(hook func()) {
	b.mu.Lock()
	b.hook = hook
	b.mu.Unlock()
}

// retryPlayer 造一个带残留队列的玩家:卸载时要先把残留提交上去,写入器一失败
// 这个玩家就释放不掉——正是数据库不可用时停服卡住的形状。
func retryPlayer(t *testing.T, uid string, b *retryBulk) *player.Player {
	t.Helper()
	m := updater.New()
	m.Config.BulkWrite = func(*updater.Updater) updater.BulkWrite { return b }
	p := player.New(uid, false)
	p.Updater = m.New(p)
	if _, err := p.Updater.Loading(true); err != nil {
		t.Fatal(err)
	}
	if err := p.Reset(); err != nil {
		t.Fatal(err)
	}
	p.BulkWrite()
	if _, err := p.Submit(); err == nil {
		t.Fatal("测试前置:构造残留的提交应当失败")
	}
	p.Release()
	manage.Store(p.Key(), p)
	//用例结束把残留清掉:残留队列数是进程级计数,不清会漏给后面的用例
	//(Prepare 的 READY 条件里有它)
	t.Cleanup(func() {
		b.setFailUntil(0)
		p.Lock()
		p.Reset()
		p.Release()
		p.Unlock()
	})
	return p
}

func retryOptions(t *testing.T, interval time.Duration) {
	t.Helper()
	old := Options.FlushRetryInterval
	Options.FlushRetryInterval = interval
	t.Cleanup(func() { Options.FlushRetryInterval = old })
}

// flushTimeout 调小等在途归还的上界(测试结束恢复)
func flushTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := Options.FlushTimeout
	Options.FlushTimeout = d
	t.Cleanup(func() { Options.FlushTimeout = old })
}

// waitCalls 等写入器的提交次数达到 n,超时则报错
func waitCalls(t *testing.T, b *retryBulk, n int) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); b.Calls() < n; {
		if time.Now().After(end) {
			t.Fatalf("等待第 %d 次提交超时,实得 %d", n, b.Calls())
		}
		time.Sleep(time.Millisecond)
	}
}

// holder 一个在途请求:回调里卡住直到放行,用来把保存拖到在途超时或强制截断。
// 用例怎么结束都会放行,不留占着名额的协程给后面的用例
type holder struct {
	entered  chan struct{} //已进回调(占用已登记)
	release  chan struct{} //放行
	finished chan error    //Load 的返回
	once     sync.Once
	freed    bool //已经放行并等到返回
}

// newHolder 起一个在途请求。持有者必须是干净的玩家:Load 进回调前先 Reset,
// 带失败残留的当场报错、回调不执行
func newHolder(t *testing.T, uid string) *holder {
	t.Helper()
	h := &holder{entered: make(chan struct{}), release: make(chan struct{}), finished: make(chan error, 1)}
	go func() {
		h.finished <- Load(uid, true, func(*player.Player) error {
			close(h.entered)
			<-h.release
			return nil
		})
	}()
	t.Cleanup(func() {
		if h.freed {
			return
		}
		h.unhold()
		select {
		case <-h.finished:
		case <-time.After(2 * time.Second):
			t.Error("在途请求放行后未返回")
		}
	})
	return h
}

// unhold 放行;重复调用是空操作
func (h *holder) unhold() {
	h.once.Do(func() { close(h.release) })
}

// wait 等它真的进到回调
func (h *holder) wait(t *testing.T) {
	t.Helper()
	select {
	case <-h.entered:
	case err := <-h.finished:
		t.Fatalf("在途请求未进到回调 %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("在途请求未进到回调")
	}
}

// free 放行并等它返回;重复调用是空操作
func (h *holder) free(t *testing.T) {
	t.Helper()
	if h.freed {
		return
	}
	h.unhold()
	h.freed = true
	select {
	case err := <-h.finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("在途请求放行后未返回")
	}
}

// launched 后台发起停服保存的结果
type launched struct {
	events []RetryEvent
	ok     bool
}

// launch 在另一个协程里发起并读到进度流关闭
func launch() <-chan launched {
	done := make(chan launched, 1)
	go func() {
		events, ok := flush()
		done <- launched{events, ok}
	}()
	return done
}

// waitLaunch 限时等 launch 的结果
func waitLaunch(t *testing.T, done <-chan launched, what string) launched {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(3 * time.Second):
		t.Fatal(what)
		return launched{}
	}
}

// shape 一件事件的形状:状态与轮数
type shape struct {
	state RetryState
	round int
}

// checkShape 事件序列的状态与轮数必须完全一致
func checkShape(t *testing.T, events []RetryEvent, want []shape) {
	t.Helper()
	if len(events) != len(want) {
		t.Fatalf("应有 %d 件事件 %v,实得 %d 件 %v", len(want), want, len(events), outline(events))
	}
	for i, w := range want {
		if events[i].State != w.state || events[i].Round != w.round {
			t.Fatalf("第 %d 件应为 %v,实得 %v(全部:%s)", i, w, shape{events[i].State, events[i].Round}, outline(events))
		}
	}
}

// outline 事件序列的一行概览(测试失败信息用)
func outline(events []RetryEvent) string {
	s := make([]string, len(events))
	for i, e := range events {
		s[i] = fmt.Sprintf("%v round=%d", e.State, e.Round)
	}
	return strings.Join(s, ", ")
}

// TestRetryUntilReleased 数据库短暂不可用:前几轮都失败,库恢复后释放成功——
// 每轮一件,最后一件是成功;中间事件不带报告。
func TestRetryUntilReleased(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)
	retryOptions(t, 20*time.Millisecond)
	b := &retryBulk{err: errors.New("connection refused"), failUntil: 3}
	p := retryPlayer(t, testUid(201), b)
	base := b.Calls() //构造残留那一次提交不计入轮次

	phase.Set(phase.Stopping)
	events, ok := flush()
	if !ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	checkShape(t, events, []shape{{RetryFail, 1}, {RetryFail, 2}, {RetrySuccess, 3}})
	if e := events[0]; e.Remaining != 1 || e.Error == nil || e.Error.Error() != "connection refused" || e.Report != nil {
		t.Fatalf("首轮失败事件错误:%+v", e)
	}
	e := last(t, events)
	if e.Remaining != 0 || e.Error != nil || e.Report.Total != 1 || e.Report.Released != 1 ||
		e.Report.Remaining != 0 || len(e.Report.Failed) != 0 {
		t.Fatalf("重试到成功后应全部释放,最终事件 %+v", e)
	}
	if n := b.Calls() - base; n != 3 {
		t.Fatalf("首轮 1 次 + 重试 2 次,共提交 3 次,实得 %d", n)
	}
	if _, ok := manage.Load(p.Key()); ok {
		t.Fatal("释放成功后应移出 manage")
	}
	if f := Shutdown.final.Load(); f == nil || f.State != RetrySuccess {
		t.Fatalf("最终事件应登记为成功:%+v", f)
	}
}

// TestRetryForceDuringWait 强制落在轮间等待:再起一轮,做完后不再等待。
func TestRetryForceDuringWait(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)
	retryOptions(t, 2*time.Second)
	b := &retryBulk{err: errors.New("connection refused"), failUntil: -1}
	p := retryPlayer(t, testUid(202), b)
	base := b.Calls()

	phase.Set(phase.Stopping)
	done := launch()
	waitCalls(t, b, base+1)
	time.Sleep(200 * time.Millisecond) //离开首轮的收尾,落进轮间等待(间隔 2 秒)
	Shutdown.Force()

	res := waitLaunch(t, done, "强制后保存应结束")
	if !res.ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	checkShape(t, res.events, []shape{{RetryFail, 1}, {RetryForced, 2}})
	e := last(t, res.events)
	if e.Remaining != 1 || e.Error == nil || e.Error.Error() != "connection refused" ||
		e.Report.Remaining != 1 || len(e.Report.Failed) != 1 || e.Report.Failed[0].Uid != p.Uid() {
		t.Fatalf("强制收尾应带着没保存的名单返回,最终事件 %+v", e)
	}
	if f := Shutdown.final.Load(); f == nil || f.State != RetryForced {
		t.Fatalf("最终事件应登记为强制收尾:%+v", f)
	}
	if _, ok := manage.Load(p.Key()); !ok {
		t.Fatal("没保存成功的对象应仍在 manage")
	}

	//之后的残扫不再起轮
	sweep()
	if n := b.Calls() - base; n != 2 {
		t.Fatalf("强制收尾后残扫不应再起轮,提交应为 2 次,实得 %d", n)
	}
}

// TestRetryForceDuringRound 强制落在某一轮的执行中:做完手上这一轮就结束,不再起轮。
func TestRetryForceDuringRound(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)
	retryOptions(t, 20*time.Millisecond)
	entered, gate := make(chan struct{}), make(chan struct{})
	b := &retryBulk{err: errors.New("connection refused"), failUntil: -1}
	retryPlayer(t, testUid(203), b)
	base := b.Calls()
	var once sync.Once //hook 每次提交都会调:万一又起了轮,报在断言上而不是 panic
	b.setHook(func() {
		once.Do(func() { close(entered) })
		<-gate
	})

	phase.Set(phase.Stopping)
	done := launch()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("首轮未进入提交")
	}
	Shutdown.Force()
	close(gate)

	res := waitLaunch(t, done, "强制后保存应结束")
	if !res.ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	checkShape(t, res.events, []shape{{RetryForced, 1}})
	if e := res.events[0]; e.Remaining != 1 || e.Report == nil || e.Report.Remaining != 1 || b.Calls()-base != 1 {
		t.Fatalf("做完手上这一轮(共提交 1 次)就带着没保存的名单返回,提交 %d 次,最终事件 %+v", b.Calls()-base, e)
	}
}

// TestRetryDisabled 间隔为零不重试:首轮只试一次就结束,最终事件是 RetryFail;
// 之后的残扫再试一次(照旧不重试)。
func TestRetryDisabled(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)
	retryOptions(t, 0)
	b := &retryBulk{err: errors.New("connection refused"), failUntil: -1}
	p := retryPlayer(t, testUid(204), b)
	base := b.Calls()

	phase.Set(phase.Stopping)
	done := launch()
	res := waitLaunch(t, done, "不重试时保存应立即结束")
	if !res.ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	checkShape(t, res.events, []shape{{RetryFail, 1}})
	e := res.events[0]
	if n := b.Calls() - base; n != 1 || e.Remaining != 1 || e.Report == nil || e.Report.Remaining != 1 {
		t.Fatalf("不重试时应只试一次并带着剩余返回,提交 %d 次,最终事件 %+v", n, e)
	}
	if f := Shutdown.final.Load(); f == nil || f.State != RetryFail {
		t.Fatalf("没存完也没强制,最终事件应是 RetryFail:%+v", f)
	}

	sweep()
	if n := b.Calls() - base; n != 2 {
		t.Fatalf("残扫应再试一次(同样不重试),提交应为 2 次,实得 %d", n)
	}
	if _, ok := manage.Load(p.Key()); !ok {
		t.Fatal("写不进去的玩家应仍在 manage")
	}
}

// TestForceCutsOccupiedWait 强制后不再等在途归还:首轮保存立即带着占用让位,最终事件是
// RetryBusy;残扫再放一轮,能释放的释放掉。
func TestForceCutsOccupiedWait(t *testing.T) {
	shutdownReset(t)
	flushTimeout(t, time.Minute)
	retryOptions(t, 20*time.Millisecond)
	phase.Set(phase.Started)
	uid := testUid(205)
	h := newHolder(t, uid)
	h.wait(t)

	phase.Set(phase.Stopping)
	Shutdown.Force()
	res := waitLaunch(t, launch(), "强制后不应再等在途归还(FlushTimeout 为 1 分钟)")
	e := last(t, res.events)
	if e.State != RetryBusy || e.Round != 0 || !errors.Is(e.Error, ErrInFlight) || e.Report.Occupied != 1 || e.Report.Remaining != 1 {
		t.Fatalf("强制后应带着占用让位,最终事件 %+v", e)
	}
	h.free(t)

	sweep()
	if _, ok := manage.Load(uid); ok {
		t.Fatal("残扫应释放已归还的玩家")
	}
	if f := Shutdown.final.Load(); f.State == RetryForced {
		t.Fatal("残扫这一轮全部释放,首轮的最终事件不该被改写")
	}
}

// TestSweepRetryUntilReleased 残扫路径(首轮保存在途超时、没有起轮)同样重试:
// 库恢复后释放成功。残扫只打日志,进度流里没有它的事件。
func TestSweepRetryUntilReleased(t *testing.T) {
	shutdownReset(t)
	flushTimeout(t, time.Millisecond)
	retryOptions(t, 20*time.Millisecond)
	phase.Set(phase.Started)
	b := &retryBulk{err: errors.New("connection refused"), failUntil: 4}
	p := retryPlayer(t, testUid(206), b)
	base := b.Calls()
	h := newHolder(t, testUid(210))
	h.wait(t)
	b.setFailUntil(2) //构造残留已用掉 1 次;残扫首轮(第 2 次)仍失败,重试一轮(第 3 次)成功

	phase.Set(phase.Stopping)
	res := waitLaunch(t, launch(), "首次保存应带着占用超时返回")
	e := last(t, res.events)
	if e.State != RetryBusy || e.Report.Occupied != 1 {
		t.Fatalf("在途超时的最终事件错误 %+v", e)
	}
	h.free(t)

	sweep()
	if _, ok := manage.Load(p.Key()); ok {
		t.Fatal("残扫应重试到释放成功")
	}
	if n := b.Calls() - base; n != 2 {
		t.Fatalf("残扫 2 轮(首轮失败、重试一轮成功),共提交 2 次,实得 %d", n)
	}
	if Shutdown.report.Load() != e.Report {
		t.Fatal("残扫不得覆盖首轮报告")
	}
}

// TestForceEndsWithHungHolder 在途请求卡死不归还(库里没有超时的调用就是这形状):
// 普通停服会在等归还上退不出去;强制后首轮不等、带着占用让位(最终事件 RetryBusy,
// 强制收尾只打日志、不进进度流),残扫也不等锁——持锁中的对象记为未释放,做完一轮
// 就收尾,不卡住进程。
func TestForceEndsWithHungHolder(t *testing.T) {
	shutdownReset(t)
	flushTimeout(t, time.Millisecond)
	retryOptions(t, 20*time.Millisecond)
	phase.Set(phase.Started)
	hung := testUid(211)
	h := newHolder(t, hung)
	h.wait(t)
	b := &retryBulk{err: errors.New("connection refused"), failUntil: -1}
	stuck := retryPlayer(t, testUid(212), b)
	base := b.Calls()

	phase.Set(phase.Stopping)
	Shutdown.Force()
	finished := make(chan struct{})
	go func() {
		flush()
		sweep()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("强制后仍卡在未归还的在途请求上")
	}
	if f := Shutdown.final.Load(); f == nil || f.State != RetryBusy || f.Round != 0 ||
		!errors.Is(f.Error, ErrInFlight) || f.Remaining != 1 || f.Report.Occupied != 1 || f.Report.Remaining != 2 {
		t.Fatalf("首轮应带着占用让位(remaining 记在途数,对象数在报告里),最终事件登记错误:%+v", f)
	}
	if n := b.Calls() - base; n != 1 {
		t.Fatalf("残扫应做完一轮(写失败的仍写不进去,提交 1 次)就收尾,实得 %d 次", n)
	}
	//持锁中的和写失败的两个都留在管理器里
	for _, uid := range []string{hung, stuck.Uid()} {
		if _, ok := manage.Load(uid); !ok {
			t.Fatalf("uid=%s 没保存成功,应仍在 manage", uid)
		}
	}
	h.free(t)
}

// TestWaitInflightUntilReturned 首次保存超时后在途请求又拖了一阵才归还:等待期间按
// 间隔打汇总行(不投进度流),归还后不等满当前间隔就进残扫。
func TestWaitInflightUntilReturned(t *testing.T) {
	shutdownReset(t)
	flushTimeout(t, time.Millisecond)
	retryOptions(t, 5*time.Second)
	phase.Set(phase.Started)
	uid := testUid(213)
	h := newHolder(t, uid)
	h.wait(t)

	phase.Set(phase.Stopping)
	res := waitLaunch(t, launch(), "首次保存应带着占用超时返回")
	if e := last(t, res.events); e.State != RetryBusy || e.Report.Occupied != 1 {
		t.Fatalf("在途超时的最终事件错误 %+v", e)
	}

	roundsc := make(chan int, 1)
	go func() { roundsc <- Shutdown.waitInflight() }()
	time.Sleep(100 * time.Millisecond)
	h.free(t)
	select {
	case rounds := <-roundsc:
		if rounds != 1 {
			t.Fatalf("进等待时打一行、归还前不足一个间隔,汇总行应为 1 行,实得 %d", rounds)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("归还后不应等满重试间隔(5 秒)")
	}

	sweep()
	if _, ok := manage.Load(uid); ok {
		t.Fatal("归还后的对象应由残扫释放")
	}
	if f := Shutdown.final.Load(); f.State == RetryForced {
		t.Fatal("未经强制不该是强制收尾")
	}
}

// TestFlushForcedTerminal 停服保存(Flush,进程还活着)同样一直重试:运维强制后必须
// 给出强制终态(RetryForced,带剩余对象),不能让 Progress 永远停在 running。
func TestFlushForcedTerminal(t *testing.T) {
	shutdownReset(t)
	retryOptions(t, 20*time.Millisecond)
	phase.Set(phase.Started)
	b := &retryBulk{err: errors.New("connection refused"), failUntil: -1}
	p := retryPlayer(t, testUid(214), b)
	if _, ok := Shutdown.Flush(); !ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	waitCalls(t, b, 3) //构造残留 1 次 + 首轮 + 至少一轮重试:确认卡在重试循环里
	if e := Shutdown.final.Load(); e != nil {
		t.Fatal("全部释放前不应有终态")
	}

	Shutdown.Force()
	select {
	case <-Shutdown.current.Load().done:
	case <-time.After(3 * time.Second):
		t.Fatal("强制后应给出终态")
	}
	e := Shutdown.final.Load()
	if e.State != RetryForced || e.Remaining != 1 || e.Report == nil || e.Report.Remaining != 1 {
		t.Fatalf("强制后终态应为 forced 并带着剩余对象:%+v", e)
	}
	if p2 := Shutdown.Progress(); p2.State != "forced" || p2.Remaining != 1 {
		t.Fatalf("Progress 应反映强制终态:%+v", p2)
	}
	if _, ok := manage.Load(p.Key()); !ok {
		t.Fatal("没保存成功的对象应仍在 manage")
	}
}

// TestFlushForcedWithHungHolder 在途请求卡死:Flush 开头在等在途归还——强制后不等,
// 给出 busy 终态(报告记下占用);持锁中的对象原样留在管理器里。
func TestFlushForcedWithHungHolder(t *testing.T) {
	shutdownReset(t)
	retryOptions(t, 20*time.Millisecond)
	phase.Set(phase.Started)
	hung := testUid(215)
	h := newHolder(t, hung)
	h.wait(t)
	if _, ok := Shutdown.Flush(); !ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	Shutdown.Force()
	select {
	case <-Shutdown.current.Load().done:
	case <-time.After(3 * time.Second):
		t.Fatal("强制后应不等在途归还并给出终态")
	}
	h.free(t)
	e := Shutdown.final.Load()
	if e.State != RetryBusy || e.Report == nil || e.Report.Occupied != 1 {
		t.Fatalf("强制后应不等在途归还,终态 busy 记下占用:%+v", e)
	}
	if _, ok := manage.Load(hung); !ok {
		t.Fatal("持锁中的对象应仍在 manage")
	}
}

// TestProgressDropsOldestWhenFull 没有读者时保存照常推进:进度流满了丢最旧的一件,
// 留下的是最近的 capacity 件,最终事件一定还在并且排在最后。
func TestProgressDropsOldestWhenFull(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)
	retryOptions(t, 5*time.Millisecond)
	b := &retryBulk{err: errors.New("connection refused"), failUntil: -1}
	retryPlayer(t, testUid(224), b)
	base := b.Calls()

	phase.Set(phase.Stopping)
	ch, ok := Shutdown.Flush()
	if !ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	//拿着流不读:等轮数超过进度流容量
	deadline := time.Now().Add(10 * time.Second)
	for b.Calls() < base+progressCap+10 {
		if time.Now().After(deadline) {
			t.Fatalf("没有读者时保存应照常重试,提交次数停在 %d", b.Calls()-base)
		}
		time.Sleep(time.Millisecond)
	}
	Shutdown.Force()
	<-Shutdown.current.Load().done

	//流已关闭,里面剩的就是没被丢掉的
	var events []RetryEvent
	for e := range ch {
		events = append(events, e)
	}
	if len(events) != progressCap {
		t.Fatalf("进度流应只留最近的 %d 件,实得 %d 件:%s", progressCap, len(events), outline(events))
	}
	e := last(t, events)
	if e.State != RetryForced || e.Remaining != 1 || e.Report == nil || e.Report.Remaining != 1 {
		t.Fatalf("最终事件应被保留并排在最后:%+v", e)
	}
	//最终事件之前是一轮失败;强制落在轮间等待时最终事件多一轮,落在某一轮执行中则是同一轮
	fail := events[len(events)-2]
	if fail.State != RetryFail || e.Round-fail.Round < 0 || e.Round-fail.Round > 1 {
		t.Fatalf("最终事件之前应是一轮失败:%+v,最终事件 %+v", fail, e)
	}
	if events[0].State != RetryFail || events[0].Round <= 1 {
		t.Fatalf("最旧的几件应已被丢掉,首件 %+v", events[0])
	}
	for i := 1; i < len(events)-1; i++ {
		if events[i].State != RetryFail || events[i].Round != events[i-1].Round+1 {
			t.Fatalf("留下的应是连续的几轮:%s", outline(events))
		}
	}
}

// TestReleaseAllTopError 一轮释放的结果只回出现最多的那个原因:写失败的回原始错误,
// 状态不允许释放的回包装后的哨兵错误(errors.Is 可判),每轮重新统计。
func TestReleaseAllTopError(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)
	b := &retryBulk{err: errors.New("connection refused"), failUntil: -1}
	retryPlayer(t, testUid(207), b)
	retryPlayer(t, testUid(208), b)
	locked := player.New(testUid(209), false)
	atomic.StoreInt32(&locked.Status, player.StatusLocked)
	manage.Store(locked.Key(), locked)

	r := releaseAll(collect(), false)
	if r.total != 3 || r.failed != 3 || r.round != 1 || r.forced ||
		r.top == nil || r.top.Error() != "connection refused" {
		t.Fatalf("三个对象都不该释放成功,主要原因是出现最多的写失败,实得 %+v top=%v", r, r.top)
	}

	//多数是状态不允许释放时,主要原因换成它
	for _, uid := range []string{testUid(221), testUid(222), testUid(223)} {
		p := player.New(uid, false)
		atomic.StoreInt32(&p.Status, player.StatusLocked)
		manage.Store(p.Key(), p)
	}
	r = releaseAll(collect(), false)
	if r.total != 6 || r.failed != 6 || r.top == nil ||
		!errors.Is(r.top, ErrNotReleasable) || !strings.Contains(r.top.Error(), "Locked") {
		t.Fatalf("主要原因是状态不允许释放,实得 %+v top=%v", r, r.top)
	}
}

// TestRetryEventLine 汇总行是给进程外的运维工具读的:键值对、状态词取自枚举、
// 成功不带 remaining/reason;枚举从 1 起,零值不是合法状态。
func TestRetryEventLine(t *testing.T) {
	refused := errors.New("connection refused")
	cases := []struct {
		e    RetryEvent
		want string
	}{
		{RetryEvent{State: RetryFail, Round: 3, Remaining: 12, Error: refused, Elapsed: 35 * time.Second},
			`shutdown-retry=fail round=3 remaining=12 elapsed=35s reason="connection refused"`},
		{RetryEvent{State: RetryBusy, Round: 1, Remaining: 3, Error: ErrInFlight, Elapsed: 30 * time.Second},
			`shutdown-retry=busy round=1 remaining=3 elapsed=30s reason="在途请求未归还"`},
		{RetryEvent{State: RetrySuccess, Round: 5, Elapsed: 25 * time.Second},
			"shutdown-retry=success round=5 elapsed=25s"},
		{RetryEvent{State: RetryForced, Round: 8, Remaining: 4, Error: refused, Elapsed: 100 * time.Second},
			`shutdown-retry=forced round=8 remaining=4 elapsed=1m40s reason="connection refused"`},
	}
	for _, c := range cases {
		if got := c.e.line(); got != c.want {
			t.Fatalf("状态 %v:\n got %s\nwant %s", c.e.State, got, c.want)
		}
	}

	var order []string
	for _, s := range []RetryState{RetryBusy, RetryFail, RetrySuccess, RetryForced} {
		order = append(order, s.String())
	}
	if strings.Join(order, ",") != "busy,fail,success,forced" || RetryBusy != 1 || RetryState(0).String() != "unknown" {
		t.Fatalf("枚举应从 1 起、状态词为枚举名的小写,实得 %v(首值 %d)", order, RetryBusy)
	}
}
