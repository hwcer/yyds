package players

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/players/player"
)

// 保存失败按间隔重试，FlushTimeout 到点停止调度，等在途保存结束后判定结果。
// failed 可 Reset 再 Flush。失败对象留在管理器里,欠账状态在 Player
// 自己的 Updater 上(残留队列),下一轮遍历到它再试。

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

// flushDeadline 设置本轮调度预算(测试结束恢复)
func flushDeadline(t *testing.T, d time.Duration) {
	t.Helper()
	old := Options.FlushTimeout
	Options.FlushTimeout = d
	t.Cleanup(func() { Options.FlushTimeout = old })
}

// TestFlushRetryUntilReleased 库短暂不可用:按间隔重试,库恢复后本轮收敛到 success;
// 期间状态保持 flushing,玩家欠账由自己的 Updater 持有。
func TestFlushRetryUntilReleased(t *testing.T) {
	shutdownReset(t)
	retryOptions(t, 20*time.Millisecond)
	flushDeadline(t, 5*time.Second)
	phase.Set(phase.Started)
	b := &retryBulk{err: errors.New("connection refused"), failUntil: 2}
	p := retryPlayer(t, testUid(214), b)

	withFlushClock(t, func(t *testing.T) {
		ch, ok := Shutdown.Flush()
		if !ok {
			t.Fatal("首个调用者应拿到发起权")
		}
		synctest.Wait() // 首次保存已结束，正在等重试间隔
		if Shutdown.Status() != ShutdownStatusFlushing {
			t.Fatalf("失败重试期间应为 flushing,实得 %v", Shutdown.Status())
		}
		rep := Shutdown.Report()
		if rep == nil || len(rep.Failed) != 1 || rep.Failed[0].Uid != p.Uid() {
			t.Fatalf("重试期间应能查询首次失败的玩家，实得 %+v", rep)
		}
		b.setFailUntil(0) //库恢复
		<-ch
	})
	if Shutdown.Status() != ShutdownStatusSuccess {
		t.Fatalf("库恢复后应成功,实得 %v", Shutdown.Status())
	}
	if rep := Shutdown.Report(); rep == nil || rep.Released != 1 || rep.Remaining != 0 || len(rep.Failed) != 0 {
		t.Fatalf("成功报告错误:%+v", rep)
	}
	if _, ok := manage.Load(p.Key()); ok {
		t.Fatal("欠账清偿后玩家应已释放")
	}
}

// TestFlushTimeoutFailed 一直失败:预算耗尽后置 failed,玩家留在管理器;
// failed → Reset → 再 Flush 成功走通。
func TestFlushTimeoutFailed(t *testing.T) {
	shutdownReset(t)
	retryOptions(t, 20*time.Millisecond)
	flushDeadline(t, 200*time.Millisecond)
	phase.Set(phase.Started)
	b := &retryBulk{err: errors.New("connection refused"), failUntil: -1}
	p := retryPlayer(t, testUid(215), b)

	ch, ok := Shutdown.Flush()
	if !ok {
		t.Fatal("首个调用者应拿到发起权")
	}
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("超时后应结束本轮")
	}
	if Shutdown.Status() != ShutdownStatusFailed {
		t.Fatalf("超时应置 failed,实得 %v", Shutdown.Status())
	}
	rep := Shutdown.Report()
	if rep == nil || rep.Released != 0 || rep.Remaining != 1 || len(rep.Failed) != 1 {
		t.Fatalf("多次重试后只应保留最后一次失败报告，实得 %+v", rep)
	}
	if v := rep.Failed[0]; v.Uid != p.Uid() || v.Reason != b.err.Error() {
		t.Fatalf("失败明细应包含玩家 UID 和写入错误，实得 %+v", v)
	}
	if _, ok := manage.Load(p.Key()); !ok {
		t.Fatal("没保存成功的玩家应仍在 manage(欠账在自己身上)")
	}
	//成功之后才允许 Close 的口径由 Close 的状态门保证;failed 下 Close 不执行
	//非 Success/None 状态:Reset 只收 failed
	if Shutdown.Reset() != true {
		t.Fatal("failed 应可复位")
	}
	if Shutdown.Status() != ShutdownStatusReset {
		t.Fatalf("复位后应为 reset,实得 %v", Shutdown.Status())
	}
	if Shutdown.Report() != nil {
		t.Fatal("复位应清空失败报告")
	}
	b.setFailUntil(0) //库恢复,第二轮收敛
	if !flushXX(t) {
		t.Fatal("复位后应能再次发起")
	}
	if Shutdown.Status() != ShutdownStatusSuccess {
		t.Fatalf("第二轮应成功,实得 %v", Shutdown.Status())
	}
}

// 脚本收尾和第一次写入共耗时 900ms，剩余的 100ms 不够再等一次重试。
func TestFlushSharesDeadline(t *testing.T) {
	shutdownReset(t)
	manage = player.NewManage()
	flushDeadline(t, time.Second)
	retryOptions(t, 200*time.Millisecond)
	b := &retryBulk{err: errors.New("connection refused"), failUntil: -1}
	retryPlayer(t, testUid(218), b)
	b.setHook(func() { time.Sleep(300 * time.Millisecond) })
	withFlushClock(t, func(t *testing.T) {
		Shutdown.Go(func(ctx context.Context) {
			<-ctx.Done()
			time.Sleep(600 * time.Millisecond)
		})
		start := time.Now()
		if !flushXX(t) || Shutdown.Status() != ShutdownStatusFailed {
			t.Fatal("本轮应失败")
		}
		if elapsed := time.Since(start); elapsed != time.Second || b.Calls() != 2 {
			t.Fatalf("构造残留后只应提交一次，耗时 %v，累计提交 %d 次", elapsed, b.Calls())
		}
	})
	b.setHook(nil)
}

// 单 worker 的第一笔写入跨过截止时间。只有一个玩家时仍可成功；
// 还有玩家排队时不能再派发，必须等下一次 Flush。
func TestFlushSoftDeadline(t *testing.T) {
	for name, count := range map[string]int{"全部已开始": 1, "还有未派发玩家": 2} {
		t.Run(name, func(t *testing.T) {
			shutdownReset(t)
			manage = player.NewManage()
			flushDeadline(t, time.Second)
			workers := Options.MigrateWorker
			Options.MigrateWorker = 1
			t.Cleanup(func() { Options.MigrateWorker = workers })
			b := &retryBulk{err: errors.New("connection refused"), failUntil: -1}
			for i := range count {
				retryPlayer(t, testUid(uint64(219+i)), b)
			}
			b.setFailUntil(0)
			withFlushClock(t, func(t *testing.T) {
				b.setHook(func() { time.Sleep(2 * time.Second) })
				ch, ok := Shutdown.Flush()
				if !ok {
					t.Fatal("应能发起保存")
				}
				time.Sleep(1500 * time.Millisecond)
				if Shutdown.Status() != ShutdownStatusFlushing || Shutdown.Reset() {
					t.Fatal("在途写入结束前不允许复位")
				}
				<-ch
				b.setHook(nil)
				if b.Calls() != count+1 {
					t.Fatal("超时后不应再派发玩家")
				}
				if count == 2 {
					rep := Shutdown.Report()
					if rep == nil || rep.Released != 1 || len(rep.Failed) != 1 || rep.Failed[0].Reason != "停服保存超时，未调度" {
						t.Fatalf("应列出超时未调度的玩家，实得 %+v", rep)
					}
					if Shutdown.Status() != ShutdownStatusFailed || !Shutdown.Reset() || !flushXX(t) {
						t.Fatal("未派发的玩家应留到复位后再保存")
					}
				}
				if Shutdown.Status() != ShutdownStatusSuccess || Shutdown.Report().Released != 1 {
					t.Fatal("本次应成功释放一个玩家")
				}
			})
		})
	}
}

// TestResetGuards 只有 failed 能复位:none/success/flushing 一律拒绝。
func TestResetGuards(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)

	if Shutdown.Reset() {
		t.Fatal("正常运行态不应可复位")
	}
	if _, ok := Shutdown.Flush(); !ok {
		t.Fatal("首个调用者应拿到发起权")
	}
	if Shutdown.Reset() {
		t.Fatal("flushing 中不应可复位")
	}
	waitStatus(t, ShutdownStatusSuccess, 3*time.Second)
	if Shutdown.Reset() {
		t.Fatal("success 后不应可复位(脚本已关,没有回头路)")
	}
}

// 系统停服期间只有 OnStopping 可以重试，公开接口不能复位或抢先发起新一轮。
func TestResetRejectedDuringShutdown(t *testing.T) {
	shutdownReset(t)
	newManage()
	flushDeadline(t, time.Second)
	retryOptions(t, 2*time.Second)
	retryPlayer(t, testUid(221), &retryBulk{err: errors.New("connection refused"), failUntil: -1})
	withFlushClock(t, func(t *testing.T) {
		phase.Set(phase.Started)
		if !flushXX(t) {
			t.Fatal("运维保存未启动")
		}
		rep := Shutdown.Report()
		if Shutdown.Status() != ShutdownStatusFailed || rep == nil || len(rep.Failed) != 1 {
			t.Fatalf("应记录本轮失败，状态 %v，报告 %+v", Shutdown.Status(), rep)
		}
		for _, stage := range []phase.Type{phase.Stopping, phase.Stopped} {
			phase.Set(stage)
			if Shutdown.Reset() || Shutdown.Status() != ShutdownStatusFailed || Shutdown.Report() != rep {
				t.Fatalf("%v 阶段应拒绝复位并保留失败状态和报告", stage)
			}
			if _, ok := Shutdown.Flush(); ok {
				t.Fatalf("%v 阶段保存失败后不应再次发起 Flush", stage)
			}
		}
	})
}

func TestStoppingRetriesOnlyOnNextClose(t *testing.T) {
	shutdownReset(t)
	newManage()
	flushDeadline(t, time.Second)
	retryOptions(t, 2*time.Second)
	// 第一次写入用于构造残留。此后每轮预算只够尝试一次。
	slow := &retryBulk{err: errors.New("connection refused"), failUntil: 3}
	fast := &retryBulk{err: slow.err, failUntil: 1}
	p := retryPlayer(t, testUid(222), slow)
	retryPlayer(t, testUid(223), fast)
	withFlushClock(t, func(t *testing.T) {
		phase.Set(phase.Stopping)
		for i := range 2 {
			start := time.Now()
			if err := Shutdown.OnStopping(); err == nil || time.Since(start) != time.Second {
				t.Fatalf("本轮超时应返回错误，耗时 %v，错误 %v", time.Since(start), err)
			}
			time.Sleep(5 * time.Second)
			rep := Shutdown.Report()
			if Shutdown.Status() != ShutdownStatusFailed || rep == nil ||
				len(rep.Failed) != 1 || rep.Failed[0].Uid != p.Uid() || slow.Calls() != i+2 {
				t.Fatalf("第 %d 轮失败后应保留报告并等待重试，状态 %v，报告 %+v", i+1, Shutdown.Status(), rep)
			}
			if Shutdown.Reset() || Shutdown.Healthy() {
				t.Fatal("系统停服重试期间不应复位或重新开放服务")
			}
			if _, ok := Shutdown.Flush(); ok {
				t.Fatal("运维不能抢先启动下一轮")
			}
		}
		if err := Shutdown.OnStopping(); err != nil || Shutdown.Status() != ShutdownStatusSuccess {
			t.Fatalf("第三次关闭应成功，状态 %v，错误 %v", Shutdown.Status(), err)
		}
		rep := Shutdown.Report()
		if rep == nil || rep.Total != 1 || rep.Released != 1 || fast.Calls() != 2 || slow.Calls() != 4 {
			t.Fatalf("后续轮次只应处理未成功释放的玩家，报告 %+v", rep)
		}
		if err := Shutdown.OnStopping(); err != nil || slow.Calls() != 4 || Shutdown.Report() != rep {
			t.Fatal("成功后不应再次保存")
		}
	})
}

func TestStoppingTakesOverFailedFlush(t *testing.T) {
	shutdownReset(t)
	newManage()
	flushDeadline(t, time.Second)
	retryOptions(t, 2*time.Second)
	b := &retryBulk{err: errors.New("connection refused"), failUntil: 2}
	retryPlayer(t, testUid(224), b)
	withFlushClock(t, func(t *testing.T) {
		phase.Set(phase.Started)
		if !flushXX(t) || Shutdown.Status() != ShutdownStatusFailed {
			t.Fatal("运维保存应失败并等待人工处理")
		}
		time.Sleep(5 * time.Second)
		if b.Calls() != 2 || Shutdown.Status() != ShutdownStatusFailed {
			t.Fatal("运维保存失败后不应自动重试")
		}
		phase.Set(phase.Stopping)
		if err := Shutdown.OnStopping(); err != nil || Shutdown.Status() != ShutdownStatusSuccess || b.Calls() != 3 {
			t.Fatalf("系统停服应接手运维失败的保存，状态 %v，错误 %v", Shutdown.Status(), err)
		}
	})
}

// TestFlushFailedRetainsPlayers 一直失败时:每轮重试都重新遍历到失败玩家,
// 提交次数持续增长(欠账在玩家身上,外层只管再遍历)。
func TestFlushFailedRetainsPlayers(t *testing.T) {
	shutdownReset(t)
	retryOptions(t, 20*time.Millisecond)
	flushDeadline(t, 150*time.Millisecond)
	phase.Set(phase.Started)
	b := &retryBulk{err: errors.New("connection refused"), failUntil: -1}
	retryPlayer(t, testUid(216), b)

	ch, ok := Shutdown.Flush()
	if !ok {
		t.Fatal("首个调用者应拿到发起权")
	}
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("超时后应结束本轮")
	}
	if b.Calls() < 3 { //构造 1 + 至少两轮保存
		t.Fatalf("失败期间应按间隔重试,提交次数 %d", b.Calls())
	}
	if Shutdown.Status() != ShutdownStatusFailed {
		t.Fatalf("持续失败最终应为 failed,实得 %v", Shutdown.Status())
	}
}
