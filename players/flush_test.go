package players

import (
	"strings"
	"testing"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosmo"
	"github.com/hwcer/yyds/errors"
	"github.com/hwcer/yyds/players/player"
)

// 本文件钉 F3 的停服语义:服务窗口跟随 phase、占用计数配对、Flush 幂等与报告。

// flushReset 还原 Flusher 的状态(首次报告是一次性的进程级事实,不清掉会让后续
// 用例拿到旧报告;准备门单向、准备轮一轮一次,不在用例间复位会把后续任务用例
// 的门全关掉)。
func flushReset(t *testing.T) {
	reset(t)
	manage = player.NewManage()
	t.Cleanup(func() {
		Flusher.report.Store(nil)
		Flusher.saving.Store(false)
		Flusher.occupied.Store(0)
		Flusher.state.Store(PrepareIdle)
		Flusher.result.Store(nil)
		Flusher.Unresolved = cosmo.Unresolved //回 init 默认
	})
}

// TestServiceWindowFollowsPhase Serviceable 拒 !Started;Available 到 Stopping 前放行、
// Stopping 起拒新访问——「Stopping 期间放行在途」不是这里放行,是 Flush 等占用归零。
func TestServiceWindowFollowsPhase(t *testing.T) {
	flushReset(t)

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
	flushReset(t)
	phase.Set(phase.Started)

	uid := testUid(80)
	var inside int64
	if _, err := newBatch([]string{uid}, nil, func(l player.Locker, _ any) (any, error) {
		inside = Flusher.occupied.Load()
		return nil, nil
	}); err != nil {
		t.Fatalf("批量锁:%v", err)
	}
	if inside != 1 {
		t.Fatalf("批量锁执行期间占用应为 1,实得 %d", inside)
	}
	if n := Flusher.occupied.Load(); n != 0 {
		t.Fatalf("归还完毕占用应归零,实得 %d", n)
	}

	//拒绝路径只瞬时计数:入口 +1、同步返回即归零——计数在函数第一行(关死
	//Available 通过后被调度暂停、Flush 看不见的窗口),调用返回后必须已归零
	if err := Get(uid, func(*player.Player) error { return nil }); err != errors.ErrNotOnline {
		t.Fatalf("不在线应回 ErrNotOnline,实得 %v", err)
	}
	if n := Flusher.occupied.Load(); n != 0 {
		t.Fatalf("拒绝路径返回后占用应归零,实得 %d", n)
	}
}

// TestFlushNoContainer 没有玩家容器的进程:空报告收口 + 幂等(重复调用同一份报告)。
func TestFlushNoContainer(t *testing.T) {
	flushReset(t)
	manage = nil

	r := Flusher.Flush()
	if r.Total != 0 || r.Released != 0 || len(r.Failed) != 0 || r.Occupied != 0 {
		t.Fatalf("无容器应为空报告,实得 %+v", r)
	}
	if again := Flusher.Flush(); again != r {
		t.Fatal("Flush 幂等:重复调用应返回同一份报告")
	}
}

// TestFlushLoserWaitsForReport 执行权被占(等价于 Prepare worker 先起步、信号
// 后到):后到者不重入保存,等胜者发布后拿到同一份报告。
func TestFlushLoserWaitsForReport(t *testing.T) {
	flushReset(t)
	if !Flusher.saving.CompareAndSwap(false, true) {
		t.Fatal("测试前置:夺取执行权失败")
	}
	won := &FlushReport{Total: 7}
	done := make(chan *FlushReport, 1)
	go func() { done <- Flusher.Flush() }()
	select {
	case r := <-done:
		t.Fatalf("执行权被占时不应返回:%+v", r)
	case <-time.After(30 * time.Millisecond):
	}
	Flusher.report.Store(won)
	if r := <-done; r != won {
		t.Fatalf("后到者应拿到胜者发布的同一份报告:%+v", r)
	}
}

// TestFlushReleasesAll 有玩家对象时:全量保存释放、报告计数正确、manage 清空、幂等。
func TestFlushReleasesAll(t *testing.T) {
	flushReset(t)
	phase.Set(phase.Started)

	//两个懒加载玩家进 manage(批量锁路径,StatusNone)
	uids := []string{testUid(81), testUid(82)}
	if _, err := newBatch(uids, nil, func(l player.Locker, _ any) (any, error) {
		return nil, nil
	}); err != nil {
		t.Fatalf("批量锁:%v", err)
	}

	phase.Set(phase.Stopping)
	r := Flusher.Flush()
	if r.Total != len(uids) {
		t.Fatalf("Total=%d, want %d", r.Total, len(uids))
	}
	if r.Released != r.Total {
		t.Fatalf("Released=%d, want %d(报告 %+v)", r.Released, r.Total, r)
	}
	if len(r.Failed) != 0 || r.Locked != 0 || r.Occupied != 0 {
		t.Fatalf("不应有失败项,报告 %+v", r)
	}
	for _, uid := range uids {
		if _, ok := manage.Load(uid); ok {
			t.Fatalf("uid=%s 释放后应已移出 manage", uid)
		}
	}
	if again := Flusher.Flush(); again != r {
		t.Fatal("Flush 幂等:重复调用应返回同一份报告")
	}

	// 已保存的报告不被后续残扫覆盖。
	tail := player.New(testUid(83), false)
	manage.Store(tail.Key(), tail)
	shutdown()
	if _, ok := manage.Load(tail.Key()); ok || Flusher.Flush() != r {
		t.Fatal("增量残扫应释放剩余对象并保留首次报告")
	}
}

func TestShutdownWithoutEvent(t *testing.T) {
	flushReset(t)
	old := migrate
	t.Cleanup(func() { migrate = old })
	migrate = make(chan *migrateTask, 1)
	p := player.New(testUid(84), false)
	manage.Store(p.Key(), p)
	ran := false
	migratePost(&migrateTask{p: p, handles: []migrateFunc{func(*player.Player) { ran = true }}})
	phase.Set(phase.Stopping)
	shutdown()
	if !ran || Flusher.report.Load() == nil || Flusher.report.Load().Released != 1 || Flusher.occupied.Load() != 0 {
		t.Fatalf("未收到停止事件也应先排空再保存，报告 %+v", Flusher.report.Load())
	}
}

func TestStopRejectsNewAccess(t *testing.T) {
	flushReset(t)
	phase.Set(phase.Stopping)
	uid := testUid(85)
	for _, err := range []error{
		Get(uid, nil), Caller(uid, nil), Load(uid, true, nil), Login(uid, false, nil, nil),
	} {
		if err != errors.ErrServerClosed {
			t.Fatalf("停止后应拒绝访问，实得 %v", err)
		}
	}
	if _, err := Locker([]string{uid}, nil, nil); err != errors.ErrServerClosed || Flusher.occupied.Load() != 0 {
		t.Fatalf("批量锁拒绝后占用应为零，实得 %v, %d", err, Flusher.occupied.Load())
	}
	old := playersMemory.Swap(123)
	defer playersMemory.Store(old)
	worker()
	if playersMemory.Load() != 123 || Flusher.occupied.Load() != 0 {
		t.Fatal("停止后不应扫描玩家")
	}
}

func TestFlushTimeoutBeforeCancel(t *testing.T) {
	flushReset(t)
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
	result := make(chan *FlushReport, 1)
	go func() { result <- Flusher.Flush() }()
	var r *FlushReport
	select {
	case r = <-result:
		close(cancel)
	case <-time.After(2 * time.Second):
		close(cancel)
		<-finished
		<-result
		t.Fatal("超时后不能等持锁请求归还，否则无法发出取消信号")
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if r.Occupied != 1 || r.Remaining != 1 || r.Released != 0 || len(r.Failed) != 1 ||
		r.Failed[0].Uid != uid || !strings.Contains(r.Failed[0].Reason, "None") {
		t.Fatalf("超时报告错误 %+v", r)
	}
	shutdown()
	if _, ok := manage.Load(uid); ok || Flusher.occupied.Load() != 0 {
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

func TestCheckShutdownStillLocked(t *testing.T) {
	flushReset(t)
	phase.Set(phase.Stopped)
	if _, ok := CheckShutdown(0); ok {
		t.Fatal("缺少首次报告时不能核对")
	}
	phase.Set(phase.Stopping)
	p := player.New(testUid(89), false)
	p.Status = player.StatusLocked
	manage.Store(p.Key(), p)
	first := Flusher.Flush()
	// 在第一次快照之外又出现的对象也必须计入最终核对。
	tail := player.New(testUid(90), false)
	tail.Status = player.StatusLocked
	manage.Store(tail.Key(), tail)
	shutdown()
	phase.Set(phase.Stopped)
	r, ok := CheckShutdown(0)
	if !ok || first.Locked != 1 || len(first.Failed) != 1 || first.Failed[0].Uid != p.Uid() ||
		r.Remaining != 2 || r.Locked != 2 || len(r.Failed) != 2 {
		t.Fatalf("首次保存 %+v，残扫后 %+v", first, r)
	}
	want := map[string]bool{p.Uid(): true, tail.Uid(): true}
	for _, f := range r.Failed {
		if !want[f.Uid] || !strings.Contains(f.Reason, "Locked") {
			t.Fatalf("未释放明细错误 %+v", f)
		}
		delete(want, f.Uid)
	}
}

func TestQueuedBatchIsOccupied(t *testing.T) {
	flushReset(t)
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
	for Flusher.occupied.Load() != 2 {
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
	if Flusher.occupied.Load() != 0 {
		t.Fatal("批量锁归还后计数未归零")
	}
}
