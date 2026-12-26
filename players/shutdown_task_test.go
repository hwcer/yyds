package players

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/scc"
	"github.com/hwcer/yyds/players/player"
)

// TestTasksDuringStop 结算脚本与停服的协同:单轮 panic 不影响后续轮次;Flush 开始时
// 统一取消并等齐脚本——好公民脚本(ctx.Done 即回)不拖慢保存;停服后新脚本一律拒绝。
func TestTasksDuringStop(t *testing.T) {
	shutdownReset(t)
	manage = nil
	phase.Set(phase.Started)
	old := scc.Default
	scc.Default = scc.New(context.Background())
	defer func() {
		scc.Cancel()
		_ = scc.Wait(0)
		scc.Default = old
	}()
	var scriptTicks int32
	caught := make(chan error, 1)
	//Catch 挂在脚本真正跑的组上(Shutdown.scc),挂错组 <-caught 会永远等不到
	Shutdown.scc.Catch = func(err error) { caught <- err }
	entered := make(chan struct{})
	cancel := Shutdown.Ticker(time.Millisecond, func(ctx context.Context) {
		n := atomic.AddInt32(&scriptTicks, 1)
		if n == 1 {
			panic("测试单轮异常")
		}
		if n == 2 {
			close(entered)
			<-ctx.Done() //好公民脚本:见取消即回(脚本契约,见 Shutdown.Go)
		}
	})
	defer cancel()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("异常之后轮询没有继续")
	}
	<-caught

	ch, ok := Shutdown.Flush()
	if !ok {
		t.Fatal("首个调用者应拿到发起权")
	}
	no := func(context.Context) { t.Error("停服保存中不应获准新脚本") }
	if Shutdown.Go(no) {
		t.Error("保存中应拒绝新脚本")
	}
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("好公民脚本收尾后保存应完成")
	}
	if Shutdown.Status() != ShutdownStatusSuccess {
		t.Fatalf("脚本等齐后应成功,实得 %v", Shutdown.Status())
	}
	if atomic.LoadInt32(&scriptTicks) < 2 {
		t.Fatalf("轮次 %d", scriptTicks)
	}
}

// 在虚拟时钟内创建脚本组，避免外部通道阻止时间推进。
func withFlushClock(t *testing.T, test func(*testing.T)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		Shutdown.scc = scc.New(context.Background())
		test(t)
	})
}

// 注册和 Flush 同时竞争。所有获准的脚本都要收到取消，且在它们退出前不能结束保存。
func TestConcurrentRegistrationAndFlush(t *testing.T) {
	shutdownReset(t)
	manage = nil
	withFlushClock(t, func(t *testing.T) {
		release := make(chan struct{})
		var accepted, exited atomic.Int32
		register := func() {
			if Shutdown.Go(func(ctx context.Context) {
				<-ctx.Done()
				<-release
				exited.Add(1)
			}) {
				accepted.Add(1)
			}
		}
		register() // 保证即使 Flush 抢先，也有一个脚本需要等待
		start := make(chan struct{})
		rounds := make(chan (<-chan struct{}), 16)
		var callers sync.WaitGroup
		for range cap(rounds) {
			callers.Go(func() { <-start; register() })
			callers.Go(func() {
				<-start
				cancel := Shutdown.Ticker(time.Second, func(context.Context) {})
				cancel()
			})
			callers.Go(func() {
				<-start
				if ch, ok := Shutdown.Flush(); ok {
					rounds <- ch
				}
			})
		}
		close(start)
		callers.Wait()
		synctest.Wait()
		if len(rounds) != 1 || Shutdown.Status() != ShutdownStatusFlushing {
			t.Errorf("应只有一轮保存且仍在等脚本，实得 %d 轮，状态 %v", len(rounds), Shutdown.Status())
		}
		close(release)
		close(rounds)
		for ch := range rounds {
			<-ch
		}
		if Shutdown.Status() != ShutdownStatusSuccess || exited.Load() != accepted.Load() {
			t.Fatalf("保存未等齐脚本，状态 %v，获准 %d，已退出 %d", Shutdown.Status(), accepted.Load(), exited.Load())
		}
	})
}

func TestFlushStopsDaemon(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	phase.Set(phase.Started)
	Options.MemoryPlayer, Options.MemoryRelease = 0, 1
	Options.FlushTimeout = time.Second
	queued := scanOne(t)
	withFlushClock(t, func(t *testing.T) {
		checkStopped := func() {
			t.Helper()
			playersMemory.Store(123)
			Recycling.scan()
			if Memory() != 123 || len(backgrounds.queue) != 0 || backgrounds.post(queued) {
				t.Fatalf("%v 期间不应扫描或投递任务", Shutdown.Status())
			}
			if !backgrounds.run(queued) || p.ReleaseTimes.Load() != 0 || p.Updater == nil {
				t.Fatalf("%v 期间不应执行已排队的回收任务", Shutdown.Status())
			}
		}

		// 运维 Flush 期间进程仍是 Started，用在途请求阻止保存抢先释放玩家。
		Shutdown.Occupied.Add()
		done, ok := Shutdown.Flush()
		if !ok {
			Shutdown.Occupied.Sub()
			t.Fatal("未启动停服保存")
		}
		func() {
			defer Shutdown.Occupied.Sub()
			checkStopped()
			<-done
			if Shutdown.Status() != ShutdownStatusFailed {
				t.Fatal("等待在途请求应超时")
			}
			checkStopped()
		}()
		if !Shutdown.Reset() {
			t.Fatal("保存失败后应能复位")
		}
		checkStopped()
		if !flushXX(t) || Shutdown.Status() != ShutdownStatusSuccess || p.ReleaseTimes.Load() != 0 || p.Updater != nil {
			t.Fatal("复位后应由 Flush 完成唯一一次释放")
		}
	})
}

func TestFlushWhileBackgroundWaitsForLock(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	Options.MemoryPlayer, Options.MemoryRelease = 0, 1
	task := scanOne(t)
	p.Lock()
	done := make(chan bool, 1)
	go func() { done <- backgrounds.run(task) }()
	select {
	case <-done:
		p.Unlock()
		t.Fatal("后台回收应等待锁")
	case <-time.After(20 * time.Millisecond):
	}
	phase.Set(phase.Stopping)
	p.Unlock()
	if !<-done || p.ReleaseTimes.Load() != 0 || p.Updater == nil {
		t.Fatal("停服后获得锁的后台任务应跳过整个请求周期")
	}
	if !flushXX(t) || Shutdown.Status() != ShutdownStatusSuccess || p.ReleaseTimes.Load() != 0 || p.Updater != nil {
		t.Fatal("停服执行池应持锁完成唯一一次释放")
	}
}

func TestFlushBypassesQueuedRecycle(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	Options.MemoryPlayer, Options.MemoryRelease = 0, 1
	Recycling.scan()
	if _, ok := backgrounds.pending.Load(p); !ok || len(backgrounds.queue) != 1 {
		t.Fatal("应有一个已登记但未执行的后台回收任务")
	}
	if !flushXX(t) || Shutdown.Status() != ShutdownStatusSuccess || p.Updater != nil {
		t.Fatal("停服保存应独立释放已排队的玩家")
	}
	if len(backgrounds.queue) != 1 || !backgrounds.run(<-backgrounds.queue) || p.ReleaseTimes.Load() != 0 {
		t.Fatal("后台积压任务应跳过，不能重复释放")
	}
	if _, ok := backgrounds.pending.Load(p); ok {
		t.Fatal("停服跳过后台任务后应撤销登记")
	}
}

func TestFlushLetsRunningMigrationFinish(t *testing.T) {
	p, bulk := heartbeatPlayer(t, player.StatusOffline)
	var done <-chan struct{}
	task := backgroundWithPlayer(p, func(*player.Player) error {
		done, _ = Shutdown.Flush()
		return nil
	}, func(p *player.Player) error {
		p.BulkWrite()
		return nil
	})
	if !backgrounds.run(task) || done == nil {
		t.Fatal("已开始的迁移应执行到结束")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("停服保存未能在迁移结束后完成")
	}
	if bulk.calls != 1 || Shutdown.Status() != ShutdownStatusSuccess || p.Updater != nil {
		t.Fatalf("迁移应完成提交，随后停服释放玩家，写入 %d 次，状态 %v", bulk.calls, Shutdown.Status())
	}
}

func TestFlushOccupiedSharesDeadline(t *testing.T) {
	shutdownReset(t)
	manage = player.NewManage()
	flushDeadline(t, time.Second)
	withFlushClock(t, func(t *testing.T) {
		Shutdown.Go(func(ctx context.Context) {
			<-ctx.Done()
			time.Sleep(600 * time.Millisecond)
		})
		Shutdown.Occupied.Add()
		start := time.Now()
		ok := flushXX(t)
		Shutdown.Occupied.Sub()
		if !ok || Shutdown.Status() != ShutdownStatusFailed || time.Since(start) != time.Second || Shutdown.Report() != nil {
			t.Fatalf("等待请求超时应在原截止时间失败且不保存，状态 %v，耗时 %v，报告 %+v", Shutdown.Status(), time.Since(start), Shutdown.Report())
		}
		if !Shutdown.Reset() || !flushXX(t) || Shutdown.Status() != ShutdownStatusSuccess {
			t.Fatal("请求结束后应能复位并重新保存")
		}
	})
}

func TestStoppingWaitsAcrossScriptTimeouts(t *testing.T) {
	shutdownReset(t)
	newManage()
	flushDeadline(t, time.Second)
	retryOptions(t, 2*time.Second)
	withFlushClock(t, func(t *testing.T) {
		if !Shutdown.Go(func(ctx context.Context) {
			<-ctx.Done()
			time.Sleep(2500 * time.Millisecond)
		}) {
			t.Fatal("结算脚本未启动")
		}
		phase.Set(phase.Stopping)
		start := time.Now()
		if err := Shutdown.OnStopping(); err == nil {
			t.Fatal("脚本未结束时应返回错误")
		}
		waiting := Shutdown.scriptsDone
		if err := Shutdown.OnStopping(); err == nil || waiting == nil || waiting != Shutdown.scriptsDone ||
			Shutdown.Status() != ShutdownStatusFailed || Shutdown.Report() != nil {
			t.Fatal("两轮脚本超时后应复用等待信号，不能提前保存或退出")
		}
		if err := Shutdown.OnStopping(); err != nil || Shutdown.Status() != ShutdownStatusSuccess || time.Since(start) != 2500*time.Millisecond {
			t.Fatalf("第三轮应在脚本退出后完成保存，状态 %v，耗时 %v，错误 %v", Shutdown.Status(), time.Since(start), err)
		}
	})
}

// 脚本耗尽调度预算时本轮直接失败，不能再得到一份完整的重试时间。
func TestFlushWaitsHungScript(t *testing.T) {
	shutdownReset(t)
	manage = player.NewManage()
	p := player.New(testUid(217), false)
	manage.Store(p.Key(), p)
	flushDeadline(t, time.Second)
	withFlushClock(t, func(t *testing.T) {
		if !Shutdown.Go(func(context.Context) { time.Sleep(1500 * time.Millisecond) }) {
			t.Fatal("正常运行应获准")
		}
		start := time.Now()
		if !flushXX(t) || Shutdown.Status() != ShutdownStatusFailed || time.Since(start) != time.Second {
			t.Fatalf("脚本超时应在一秒后失败，实得 %v，耗时 %v", Shutdown.Status(), time.Since(start))
		}
		if Shutdown.Report() != nil {
			t.Fatal("脚本超时未开始保存玩家，不应生成报告")
		}
		if _, ok := manage.Load(p.Key()); !ok {
			t.Fatal("脚本未收尾时不应释放玩家")
		}
		if !Shutdown.Reset() || !flushXX(t) || Shutdown.Status() != ShutdownStatusSuccess {
			t.Fatal("脚本收尾后应可复位并重新保存")
		}
	})
}
