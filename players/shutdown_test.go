package players

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/scc"
	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/errors"
	"github.com/hwcer/yyds/players/player"
)

// 本文件钉停服语义:服务窗口跟随 phase、状态机门、Flush 一轮一次、保存释放。

// shutdownReset 还原 Shutdown 的状态(状态机/报告/本轮通道/脚本组都是
// 一次性的进程级事实,不清掉会让后续用例拿到旧结果)。
//
// scc 脚本组一经 Cancel 就永久失效，用例间换新。重试间隔由用例显式设置。
//
// 同理关掉 updater 的灾难保护:失败提交的连续计数是进程级的,攒到
// updater.BulkWriteMaxFails 就置灾难位,此后请求的 Reset 一律被拒,约 1 秒后才由
// 监控协程解除——漏给后面的用例就是一片「Server denied service」。
func shutdownReset(t *testing.T) {
	reset(t)
	rearm := func() {
		Shutdown.mu.Lock()
		defer Shutdown.mu.Unlock()
		Shutdown.status.Store(int32(ShutdownStatusNone))
		Shutdown.report.Store(nil)
		Shutdown.current = nil
		Shutdown.scriptsDone = nil
		Shutdown.scc = scc.New(scc.Default.Context)
	}
	rearm()
	interval := Options.FlushRetryInterval
	Options.FlushRetryInterval = 0
	maxFails := updater.BulkWriteMaxFails
	updater.BulkWriteMaxFails = 0
	t.Cleanup(func() {
		Options.FlushRetryInterval = interval
		updater.BulkWriteMaxFails = maxFails
		rearm()
	})
}

// flushXX 发起停服保存并等到终态,返回是否由本次发起。
func flushXX(t *testing.T) bool {
	t.Helper()
	ch, ok := Shutdown.Flush()
	if !ok {
		return false
	}
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("等待停服保存结束超时")
	}
	return true
}

// waitStatus 轮询到目标状态(或超时.Fatal)
func waitStatus(t *testing.T, want ShutdownStatus, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for Shutdown.Status() != want {
		if time.Now().After(deadline) {
			t.Fatalf("等待状态 %v 超时,当前 %v", want, Shutdown.Status())
		}
		time.Sleep(time.Millisecond)
	}
}

// TestServiceWindowFollowsPhase Serviceable 拒 !Started;Available 到 Stopping 前放行、
// Stopping 起拒新访问——「Stopping 期间放行在途」不是这里放行,是保存等玩家锁归还。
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
	if !Shutdown.Healthy() {
		t.Fatal("正常运行 Shutdown.Available 应为真")
	}

	phase.Set(phase.Stopping)
	if err := Serviceable(); err != errors.ErrServerClosed {
		t.Fatalf("Stopping 段 Serviceable 应拒,实得 %v", err)
	}
	if err := Available(); err != errors.ErrServerClosed {
		t.Fatalf("Stopping 起 Available 应拒新访问,实得 %v", err)
	}
	if Shutdown.Healthy() {
		t.Fatal("Stopping 段 Shutdown.Available 应为假")
	}
	//维护独立维度:Stopping 段也照常可查可置
	phase.Maintain(true)
	if !phase.Maintain() {
		t.Fatal("Maintain(true) 后应处于维护")
	}
}

// TestFlushNoContainer 没有玩家容器的进程:发起即成功(空遍历),一轮一次。
func TestFlushNoContainer(t *testing.T) {
	shutdownReset(t)
	manage = nil

	if !flushXX(t) {
		t.Fatal("首个调用者应拿到发起权")
	}
	if Shutdown.Status() != ShutdownStatusSuccess {
		t.Fatalf("无玩家容器应即刻成功,实得 %v", Shutdown.Status())
	}
	rep := Shutdown.Report()
	if rep == nil || rep.Total != 0 || rep.Released != 0 || len(rep.Failed) != 0 {
		t.Fatalf("无玩家容器应为空报告,实得 %+v", rep)
	}
	if ch, ok := Shutdown.Flush(); ok || ch != nil {
		t.Fatal("一轮一次:再发起不应拿到权限")
	}
}

// TestFlushReleasesAll 有玩家对象时:全量保存释放、报告计数正确、管理器清空。
func TestFlushReleasesAll(t *testing.T) {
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
	if !flushXX(t) {
		t.Fatal("首个调用者应拿到发起权")
	}
	if Shutdown.Status() != ShutdownStatusSuccess {
		t.Fatalf("应成功,实得 %v", Shutdown.Status())
	}
	//断言不变量:快照时在册的全部释放(门关之前的迟到加载也会一并入册保存,
	//Total 不钉死本用例创建的两个——并行用例的迟至协程可能恰好落进本用例窗口)
	rep := Shutdown.Report()
	if rep == nil || rep.Released != rep.Total || rep.Remaining != 0 || len(rep.Failed) != 0 {
		t.Fatalf("报告错误 %+v", rep)
	}
	for _, uid := range uids {
		if _, ok := manage.Load(uid); ok {
			t.Fatalf("uid=%s 释放后应已移出 manage", uid)
		}
	}
	//一轮一次:再发起拿不到权限,报告不会被第二轮覆盖
	if ch, ok := Shutdown.Flush(); ok || ch != nil {
		t.Fatal("一轮一次:再发起不应拿到权限")
	}
	if Shutdown.Report() != rep {
		t.Fatal("报告不应被覆盖")
	}
}

func TestOccupiedNestedPlayerAccess(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusConnected)
	check := func(want int64) {
		t.Helper()
		if got := Shutdown.Occupied.Get(); got != want {
			t.Errorf("在途玩家数据操作数为 %d，期望 %d", got, want)
		}
	}
	err := Get(p.Uid(), func(current *player.Player) error {
		check(1)
		// 模拟 Context.GetPlayer 临时让出当前玩家锁，外层访问仍在进行。
		current.Release()
		current.Unlock()
		check(1)
		err := Load(testUid(321), true, func(*player.Player) error {
			check(2)
			return nil
		})
		current.Lock()
		check(1)
		if resetErr := current.Reset(); resetErr != nil {
			return resetErr
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	check(0)
}

// TestFlushClosesDoor 发起后门随之关上——请求、玩家访问、后台脚本一律拒绝,
// 不靠 phase.Stopping(否则请求会一边加载玩家、一边被保存释放)。
func TestFlushClosesDoor(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)
	uid := testUid(93)

	ch, ok := Shutdown.Flush()
	if !ok {
		t.Fatal("首个调用者应拿到发起权")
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
	if Shutdown.Healthy() {
		t.Fatal("关门后 Shutdown.Available 应为假")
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
	}); err != errors.ErrServerClosed {
		t.Fatalf("关门后批量锁应拒,实得 %v", err)
	}
	if got := Shutdown.Occupied.Get(); got != 0 {
		t.Fatalf("拒绝玩家访问后应归还计数，剩余 %d", got)
	}
	var ran bool
	if Shutdown.Go(func(context.Context) { ran = true }) {
		t.Fatal("关门后一次性后台脚本不应获准")
	}
	cancel := Shutdown.Ticker(time.Millisecond, func(context.Context) { ran = true })
	time.Sleep(10 * time.Millisecond)
	cancel()
	if ran {
		t.Fatal("关门后台脚本的轮次不应执行")
	}
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("等待停服保存结束超时")
	}
}

// daemon 退出不再执行队列中的任务，也不自行发起保存。
func TestRecyclingStopLeavesSavingToFlush(t *testing.T) {
	shutdownReset(t)
	manage = player.NewManage()
	queue := make(chan *background, 1)
	r := backgroundPool{queue: queue}

	p := player.New(testUid(84), false)
	manage.Store(p.Key(), p)
	ran := false
	r.post(backgroundWithPlayer(p, func(*player.Player) error { ran = true; return nil }))
	phase.Set(phase.Stopping)
	r.stop()
	if ran || r.queue != nil || Shutdown.Status() != ShutdownStatusNone {
		t.Fatalf("执行池退出不应执行积压任务或发起保存,状态 %v", Shutdown.Status())
	}
	if _, ok := manage.Load(p.Key()); !ok {
		t.Fatal("执行池退出不应释放玩家")
	}
	if err := Shutdown.OnStopping(); err != nil || Shutdown.Status() != ShutdownStatusSuccess {
		t.Fatalf("停服事件应发起保存并等待完成，状态 %v，错误 %v", Shutdown.Status(), err)
	}
	if _, ok := manage.Load(p.Key()); ok {
		t.Fatal("Flush 应释放玩家")
	}
}

func TestStoppingWaitsForActiveFlush(t *testing.T) {
	shutdownReset(t)
	manage = nil
	withFlushClock(t, func(t *testing.T) {
		release := make(chan struct{})
		Shutdown.Go(func(context.Context) { <-release })
		ch, ok := Shutdown.Flush()
		if !ok {
			t.Fatal("应能发起保存")
		}
		stopped := make(chan error, 1)
		go func() { stopped <- Shutdown.OnStopping() }()
		synctest.Wait()
		if len(stopped) != 0 {
			t.Error("停服事件没有等待已发起的 Flush")
		}
		close(release)
		if err := <-stopped; err != nil || Shutdown.Status() != ShutdownStatusSuccess {
			t.Fatalf("保存完成后应结束等待，状态 %v，错误 %v", Shutdown.Status(), err)
		}
		<-ch
	})
}

// 只在子进程中调用 Force，确认系统停服等待重试时也能立即强退。
func TestForceExitsImmediately(t *testing.T) {
	if os.Getenv("YYDS_TEST_FORCE_EXIT") == "1" {
		scc.CGO(func(context.Context) { select {} })
		Shutdown.Occupied.Add()
		Options.FlushTimeout = 20 * time.Millisecond
		Options.FlushRetryInterval = time.Minute
		phase.Set(phase.Stopping)
		go Shutdown.OnStopping()
		// 父进程负责超时。子进程测试失败同样返回 1，不能当作 Force 成功。
		for Shutdown.Status() != ShutdownStatusFailed {
			time.Sleep(time.Millisecond)
		}
		Shutdown.Force()
		return
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestForceExitsImmediately$")
	cmd.Env = append(os.Environ(), "YYDS_TEST_FORCE_EXIT=1")
	out, err := cmd.CombinedOutput()
	if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 1 || ctx.Err() != nil {
		t.Fatalf("Force 应直接以退出码 1 结束子进程，实得 %v，等待错误 %v，输出 %s", err, ctx.Err(), out)
	}
}

// TestStopRejectsNewAccess 停止后的各种访问入口一律拒绝。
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
	old := playersMemory.Swap(123)
	defer playersMemory.Store(old)
	Recycling.scan()
	if playersMemory.Load() != 123 {
		t.Fatal("停止后不应扫描玩家")
	}
}
