package players

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosmo"
	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/errors"
	"github.com/hwcer/yyds/players/player"
)

// 本文件钉停服语义:服务窗口跟随 phase、占用计数配对、关服权限、进度流与报告。

// shutdownReset 还原 Shutdown 的状态(报告、权限、占用、准备门、强制标志都是一次性的
// 进程级事实,不清掉会让后续用例拿到旧结果;准备门单向、一轮一次,不在用例间复位
// 会把后续任务用例的门全关掉)。
//
// 顺带把停服释放的重试关掉(恢复原值留在 Cleanup):默认间隔下,用例里故意留下的
// 不可释放对象(加载中等)会让保存无限重试、用例挂死;重试本身由 retry_test.go
// 显式设间隔来测。
//
// 进度流和结束信号是一次性的通道(用完即关闭),每条用例换一对新的。
//
// 同理关掉 updater 的灾难保护:失败提交的连续计数是进程级的,攒到
// updater.BulkWriteMaxFails 就置灾难位,此后请求的 Reset 一律被拒,约 1 秒后才由
// 监控协程解除——漏给后面的用例就是一片「Server denied service」。重试用例一轮就是
// 一次失败提交,很快攒够。
func shutdownReset(t *testing.T) {
	reset(t)
	manage = player.NewManage()
	Shutdown.closing.Store(false)
	Shutdown.done = make(chan struct{})
	Shutdown.progress = make(chan RetryEvent, progressCap)
	interval := Options.FlushRetryInterval
	Options.FlushRetryInterval = 0
	maxFails := updater.BulkWriteMaxFails
	updater.BulkWriteMaxFails = 0
	t.Cleanup(func() {
		Options.FlushRetryInterval = interval
		updater.BulkWriteMaxFails = maxFails
		Shutdown.report.Store(nil)
		Shutdown.final.Store(nil)
		Shutdown.occupied.Store(0)
		Shutdown.closing.Store(false)
		Shutdown.state.Store(PrepareIdle)
		Shutdown.result.Store(nil)
		Shutdown.force.Store(false)
		Shutdown.saveAt.Store(0)
		Shutdown.Unresolved = cosmo.Unresolved //回 init 默认
	})
}

// start 发起停服保存;拿到权限时读到进度流关闭,返回全部事件。没拿到权限返回 (nil, false)
func start() ([]RetryEvent, bool) {
	ch, ok := Shutdown.Start()
	if !ok {
		return nil, false
	}
	var events []RetryEvent
	for e := range ch {
		events = append(events, e)
	}
	return events, true
}

// last 进度流的最终事件:一定带报告
func last(t *testing.T, events []RetryEvent) RetryEvent {
	t.Helper()
	if len(events) == 0 {
		t.Fatal("进度流没有最终事件")
	}
	e := events[len(events)-1]
	if e.Report == nil {
		t.Fatalf("最终事件应带报告:%+v", e)
	}
	return e
}

// TestServiceWindowFollowsPhase Serviceable 拒 !Started;Available 到 Stopping 前放行、
// Stopping 起拒新访问——「Stopping 期间放行在途」不是这里放行,是保存等占用归零。
func TestServiceWindowFollowsPhase(t *testing.T) {
	shutdownReset(t)

	//Starting 后段:客户端入口已拒(Serviceable),内部访问放行(Available)——
	//players.Start 在 EventTypLoaded 就置好 manage,后启动模块的访问不能被卡死
	phase.Set(phase.Starting)
	if err := Serviceable(); err != errors.ErrServerClosed {
		t.Fatalf("Starting 段 Serviceable 应拒,实得 %v", err)
	}
	if err := Available(); err != nil {
		t.Fatalf("Starting 段 Available 应放行,实得 %v", err)
	}

	phase.Set(phase.Started)
	if err := Serviceable(); err != nil {
		t.Fatalf("Started 应可服务,实得 %v", err)
	}

	phase.Set(phase.Stopping)
	if err := Serviceable(); err != errors.ErrServerClosed {
		t.Fatalf("Stopping 段 Serviceable 应拒,实得 %v", err)
	}
	if err := Available(); err != errors.ErrServerClosed {
		t.Fatalf("Stopping 起 Available 应拒新访问,实得 %v", err)
	}
	//维护独立维度:Stopping 段也照常可查可置
	phase.Maintain(true)
	if !phase.Maintain() {
		t.Fatal("Maintain(true) 后应处于维护")
	}
}

// TestOccupancyBracket 占用计数配对:批量锁执行期间=1,归还完毕=0;
// 拒绝路径(Get 不在线)返回后计数归零。
func TestOccupancyBracket(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)

	uid := testUid(80)
	var inside int64
	if _, err := newBatch([]string{uid}, nil, func(l player.Locker, _ any) (any, error) {
		inside = Shutdown.occupied.Load()
		return nil, nil
	}); err != nil {
		t.Fatalf("批量锁:%v", err)
	}
	if inside != 1 {
		t.Fatalf("批量锁执行期间占用应为 1,实得 %d", inside)
	}
	if n := Shutdown.occupied.Load(); n != 0 {
		t.Fatalf("归还完毕占用应归零,实得 %d", n)
	}

	//拒绝路径只瞬时计数:入口 +1、同步返回即归零——计数在函数第一行(关死
	//Available 通过后被调度暂停、保存看不见的窗口),调用返回后必须已归零
	if err := Get(uid, func(*player.Player) error { return nil }); err != errors.ErrNotOnline {
		t.Fatalf("不在线应回 ErrNotOnline,实得 %v", err)
	}
	if n := Shutdown.occupied.Load(); n != 0 {
		t.Fatalf("拒绝路径返回后占用应归零,实得 %d", n)
	}
}

// TestStartNoContainer 没有玩家容器的进程:首个调用者拿到权限,立刻存完(空报告);
// 一轮一次,再发起拿不到权限。
func TestStartNoContainer(t *testing.T) {
	shutdownReset(t)
	manage = nil

	events, ok := start()
	if !ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	e := last(t, events)
	if e.State != RetrySuccess || e.Round != 0 || e.Remaining != 0 || e.Error != nil {
		t.Fatalf("无玩家容器应立刻存完,最终事件 %+v", e)
	}
	if r := e.Report; r.Total != 0 || r.Released != 0 || r.Remaining != 0 || len(r.Failed) != 0 || r.Occupied != 0 {
		t.Fatalf("无玩家容器应为空报告,实得 %+v", r)
	}
	if ch, ok := Shutdown.Start(); ok || ch != nil {
		t.Fatal("一轮一次:再发起不应拿到权限")
	}
}

// TestStartOnlyFirstGetsAuthority 关服权限只归首个调用者:后来者立即拿到 (nil, false),
// 不等、不读流、不拿结果——保存还在跑也一样。
func TestStartOnlyFirstGetsAuthority(t *testing.T) {
	shutdownReset(t)
	//占住门但不起保存:相当于首个调用者的保存正在进行
	if !Shutdown.closing.CompareAndSwap(false, true) {
		t.Fatal("测试前置:占住关门标志失败")
	}

	type gained struct {
		ch <-chan RetryEvent
		ok bool
	}
	done := make(chan gained, 1)
	go func() {
		ch, ok := Shutdown.Start()
		done <- gained{ch, ok}
	}()
	select {
	case g := <-done:
		if g.ok || g.ch != nil {
			t.Fatalf("没拿到权限的调用者应立即返回 (nil, false),实得 (%v, %v)", g.ch, g.ok)
		}
	case <-time.After(time.Second):
		t.Fatal("没拿到权限的调用者不应等待")
	}
	if Shutdown.report.Load() != nil {
		t.Fatal("没发起过保存,不应有报告")
	}
}

// TestStartReleasesAll 有玩家对象时:全量保存释放、报告计数正确、管理器清空;
// 结束信号在保存结束后关闭;一轮一次,报告不被覆盖。
func TestStartReleasesAll(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)

	//两个懒加载玩家进 manage(批量锁路径,StatusNone)
	uids := []string{testUid(81), testUid(82)}
	if _, err := newBatch(uids, nil, func(l player.Locker, _ any) (any, error) {
		return nil, nil
	}); err != nil {
		t.Fatalf("批量锁:%v", err)
	}

	phase.Set(phase.Stopping)
	select {
	case <-Shutdown.done:
		t.Fatal("保存还没发起,结束信号不应关闭")
	default:
	}
	if Shutdown.report.Load() != nil {
		t.Fatal("保存还没发起,不应有报告")
	}

	events, ok := start()
	if !ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	e := last(t, events)
	if e.State != RetrySuccess || e.Round != 1 || e.Remaining != 0 || e.Error != nil {
		t.Fatalf("首轮一次全放掉的最终事件错误:%+v", e)
	}
	r := e.Report
	if r.Total != len(uids) || r.Released != r.Total || r.Remaining != 0 ||
		len(r.Failed) != 0 || r.Locked != 0 || r.Occupied != 0 {
		t.Fatalf("报告错误 %+v", r)
	}
	<-Shutdown.done //已关闭,立即返回
	if f := Shutdown.final.Load(); f == nil || f.State != RetrySuccess || f.Report != r {
		t.Fatalf("最终事件应已登记:%+v", f)
	}
	for _, uid := range uids {
		if _, ok := manage.Load(uid); ok {
			t.Fatalf("uid=%s 释放后应已移出 manage", uid)
		}
	}

	//一轮一次:再发起拿不到权限,报告不会被第二轮覆盖
	if ch, ok := Shutdown.Start(); ok || ch != nil {
		t.Fatal("一轮一次:再发起不应拿到权限")
	}
	if Shutdown.report.Load() != r {
		t.Fatal("报告不应被覆盖")
	}

	// 已保存的报告不被后续残扫覆盖。
	tail := player.New(testUid(83), false)
	manage.Store(tail.Key(), tail)
	sweep()
	if _, ok := manage.Load(tail.Key()); ok || Shutdown.report.Load() != r {
		t.Fatal("增量残扫应释放剩余对象并保留首轮报告")
	}
}

// TestStartClosesDoor 信号之前经接口发起:门随之关上——请求、玩家访问、后台任务轮次
// 一律拒绝,不靠 phase.Stopping(否则请求会一边加载玩家、一边被保存释放)。
func TestStartClosesDoor(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)
	uid := testUid(93)

	if _, ok := start(); !ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	if err := Serviceable(); err != errors.ErrServerClosed {
		t.Fatalf("关门后 Serviceable 应拒,实得 %v", err)
	}
	if err := Available(); err != errors.ErrServerClosed {
		t.Fatalf("关门后 Available 应拒,实得 %v", err)
	}
	if Started() {
		t.Fatal("关门后玩家系统不应再算已启动")
	}
	if err := Get(uid, func(*player.Player) error {
		t.Fatal("门关后不应进到回调")
		return nil
	}); err != errors.ErrServerClosed {
		t.Fatalf("关门后 Get 应拒,实得 %v", err)
	}
	if err := Load(uid, true, func(*player.Player) error {
		t.Fatal("门关后不应进到回调")
		return nil
	}); err != errors.ErrServerClosed {
		t.Fatalf("关门后 Load 应拒,实得 %v", err)
	}
	if _, err := Locker([]string{uid}, nil, func(player.Locker, any) (any, error) {
		t.Fatal("门关后不应进到回调")
		return nil, nil
	}); err != errors.ErrServerClosed || Shutdown.occupied.Load() != 0 {
		t.Fatalf("关门后批量锁应拒且占用归零,实得 %v, %d", err, Shutdown.occupied.Load())
	}
	var ran atomic.Bool
	if Shutdown.Go(func(context.Context) { ran.Store(true) }) {
		t.Fatal("关门后一次性后台任务不应获准")
	}
	cancel := Shutdown.Ticker(time.Millisecond, func(context.Context) { ran.Store(true) })
	time.Sleep(10 * time.Millisecond)
	cancel()
	if ran.Load() {
		t.Fatal("关门后后台任务的轮次不应执行")
	}
	if Shutdown.occupied.Load() != 0 {
		t.Fatalf("拒绝之后占用应归零,实得 %d", Shutdown.occupied.Load())
	}
}

// TestSweepWithoutEvent 未收到停止事件(事件没触发):daemon 退出时的 sweep 自己发起保存。
func TestSweepWithoutEvent(t *testing.T) {
	shutdownReset(t)
	old := migrate
	t.Cleanup(func() { migrate = old })
	migrate = make(chan *migrateTask, 1)

	p := player.New(testUid(84), false)
	manage.Store(p.Key(), p)
	ran := false
	migratePost(&migrateTask{p: p, handles: []migrateFunc{func(*player.Player) { ran = true }}})
	phase.Set(phase.Stopping)
	sweep()
	r := Shutdown.report.Load()
	if !ran || r == nil || r.Released != 1 || Shutdown.occupied.Load() != 0 {
		t.Fatalf("未收到停止事件也应先排空再保存,报告 %+v", r)
	}
}

// TestStopRejectsNewAccess 停止后的各种访问入口一律拒绝,且不留占用。
func TestStopRejectsNewAccess(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Stopping)
	uid := testUid(85)
	for _, err := range []error{
		Get(uid, nil), Caller(uid, nil), Load(uid, true, nil), Login(uid, false, nil, nil),
	} {
		if err != errors.ErrServerClosed {
			t.Fatalf("停止后应拒绝访问，实得 %v", err)
		}
	}
	if _, err := Locker([]string{uid}, nil, nil); err != errors.ErrServerClosed || Shutdown.occupied.Load() != 0 {
		t.Fatalf("批量锁拒绝后占用应为零，实得 %v, %d", err, Shutdown.occupied.Load())
	}
	old := playersMemory.Swap(123)
	defer playersMemory.Store(old)
	worker()
	if playersMemory.Load() != 123 || Shutdown.occupied.Load() != 0 {
		t.Fatal("停止后不应扫描玩家")
	}
}

// TestStartTimeoutBeforeCancel 等在途归还有上限:超时后首轮保存带着占用让位,最终事件是
// RetryBusy;取消信号能发出去,余下的由退出前的 sweep 补存。
func TestStartTimeoutBeforeCancel(t *testing.T) {
	shutdownReset(t)
	old := Options.FlushTimeout
	Options.FlushTimeout = time.Millisecond
	defer func() { Options.FlushTimeout = old }()
	phase.Set(phase.Started)
	uid := testUid(86)
	entered, cancel := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- Load(uid, true, func(*player.Player) error {
			close(entered)
			<-cancel
			return nil
		})
	}()
	select {
	case <-entered:
	case err := <-finished:
		t.Fatalf("加载未进入回调 %v", err)
	}
	phase.Set(phase.Stopping)
	type result struct {
		events []RetryEvent
		ok     bool
	}
	resultc := make(chan result, 1)
	go func() {
		events, ok := start()
		resultc <- result{events, ok}
	}()
	var res result
	select {
	case res = <-resultc:
		close(cancel)
	case <-time.After(2 * time.Second):
		close(cancel)
		<-finished
		<-resultc
		t.Fatal("超时后不能等持锁请求归还，否则无法发出取消信号")
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if !res.ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	e := last(t, res.events)
	r := e.Report
	if e.State != RetryBusy || e.Round != 0 || !errors.Is(e.Error, ErrInFlight) || r.Occupied != 1 ||
		r.Remaining != 1 || r.Released != 0 || len(r.Failed) != 1 ||
		r.Failed[0].Uid != uid || !strings.Contains(r.Failed[0].Reason, "None") {
		t.Fatalf("超时报告错误 最终事件 %+v 报告 %+v", e, r)
	}

	sweep()
	if _, ok := manage.Load(uid); ok || Shutdown.occupied.Load() != 0 {
		t.Fatal("残扫必须补存超时期间的玩家")
	}
	// Stopping 段允许只读采样(F9:准备核对循环的数据源);首次报告缺失才是"不可核对"
	if _, ok := CheckShutdown(0); !ok {
		t.Fatal("已有首次报告时 Stopping 阶段应可采样核对结果")
	}
	phase.Set(phase.Stopped)
	final, ok := CheckShutdown(2)
	if !ok || final.Flush != r || final.Flush.Remaining != 1 || final.Remaining != 0 ||
		final.Occupied != 0 || final.Unresolved != 2 || final.ResidualQueues != 0 {
		t.Fatalf("残扫后核对结果错误 %+v", final)
	}
}

// TestCheckShutdownStillLocked ...
func TestCheckShutdownStillLocked(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Stopped)
	if _, ok := CheckShutdown(0); ok {
		t.Fatal("缺少首次报告时不能核对")
	}
	phase.Set(phase.Stopping)
	p := player.New(testUid(89), false)
	atomic.StoreInt32(&p.Status, player.StatusLocked)
	manage.Store(p.Key(), p)
	events, ok := start()
	if !ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	first := last(t, events).Report
	// 在第一次快照之外又出现的对象也必须计入最终核对。
	tail := player.New(testUid(90), false)
	atomic.StoreInt32(&tail.Status, player.StatusLocked)
	manage.Store(tail.Key(), tail)
	sweep()
	phase.Set(phase.Stopped)
	r, ok := CheckShutdown(0)
	if !ok || first.Locked != 1 || len(first.Failed) != 1 || first.Failed[0].Uid != p.Uid() ||
		r.Remaining != 2 || r.Locked != 2 || len(r.Failed) != 2 {
		t.Fatalf("首轮保存 %+v，残扫后 %+v", first, r)
	}
	want := map[string]bool{p.Uid(): true, tail.Uid(): true}
	for _, f := range r.Failed {
		if !want[f.Uid] || !strings.Contains(f.Reason, "Locked") {
			t.Fatalf("未释放明细错误 %+v", f)
		}
		delete(want, f.Uid)
	}
}

// TestQueuedBatchIsOccupied 已排队的批量锁请求也必须登记占用(保存等的是完整区间)。
func TestQueuedBatchIsOccupied(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)
	entered, resume := make(chan struct{}), make(chan struct{})
	done := make(chan error, 2)
	call := func(uid string, h player.LockerHandle) {
		_, err := Locker([]string{uid}, nil, h)
		done <- err
	}
	go call(testUid(87), func(player.Locker, any) (any, error) {
		close(entered)
		<-resume
		return nil, nil
	})
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("首批未执行 %v", err)
	}
	go call(testUid(88), func(player.Locker, any) (any, error) { return nil, nil })
	timeout := time.After(2 * time.Second)
	for Shutdown.occupied.Load() != 2 {
		select {
		case <-timeout:
			close(resume)
			<-done
			<-done
			t.Fatal("已排队的请求也必须登记")
		case <-time.After(time.Millisecond):
		}
	}
	close(resume)
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if Shutdown.occupied.Load() != 0 {
		t.Fatal("批量锁归还后计数未归零")
	}
}
