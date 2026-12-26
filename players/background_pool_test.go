package players

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/players/player"
)

func TestBackgroundAsyncKeepsBatches(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	backgrounds.queue = make(chan *background, 2)
	var got []int
	work := func(i int) player.Handle {
		return func(current *player.Player) error {
			if current != p {
				t.Fatal("业务应使用原实例")
			}
			got = append(got, i)
			return nil
		}
	}
	b := Background(p.Uid(), work(1))
	if !b.Async() {
		t.Fatal("首批投递失败")
	}
	b.Handle(work(2))
	if !b.Async() {
		t.Fatal("同一玩家的业务不能被去重")
	}
	b.Handle(work(3))
	if b.Async() || len(got) != 0 || Shutdown.Occupied.Get() != 2 {
		t.Fatal("队列满应拒绝投递并撤销本次登记")
	}
	if !backgrounds.run(<-backgrounds.queue) || !backgrounds.busy(p.Key()) {
		t.Fatal("另一批仍在队列内，应保留登记")
	}
	if !backgrounds.run(<-backgrounds.queue) || backgrounds.busy(p.Key()) {
		t.Fatal("最后一批执行完毕应清理登记")
	}
	if err := b.Submit(); err != nil || !slices.Equal(got, []int{1, 2, 3}) || Shutdown.Occupied.Get() != 0 {
		t.Fatalf("投递失败的回调应允许同步提交一次，got=%v err=%v", got, err)
	}
}

func TestBackgroundBusinessBeforeRecycle(t *testing.T) {
	for _, mode := range []string{"同步完成", "异步排队", "释放中到达", "重试中到达"} {
		t.Run(mode, func(t *testing.T) {
			p, _ := heartbeatPlayer(t, player.StatusOffline)
			Options.MemoryPlayer, Options.MemoryRelease = 0, 1
			var failures int32
			if mode == "重试中到达" {
				failures = 1
				p.ReleaseTimes.Store(failures)
			}
			task := scanOne(t)
			calls := 0
			b := Background(p.Uid(), func(current *player.Player) error {
				if current != p {
					t.Fatal("不应卸载后重新加载玩家")
				}
				calls++
				return nil
			})
			switch mode {
			case "同步完成":
				if err := b.Submit(); err != nil {
					t.Fatal(err)
				}
			case "异步排队":
				if !b.Async() {
					t.Fatal("业务投递失败")
				}
			case "释放中到达", "重试中到达":
				p.Updater.On(updater.EventTypeRelease, func(*updater.Updater) bool {
					if !b.Async() {
						t.Fatal("释放期间业务投递失败")
					}
					return false
				})
			}
			if !backgrounds.run(task) || p.Updater == nil {
				t.Fatal("回收应给业务让路")
			}
			if got := p.ReleaseTimes.Load(); got != failures {
				t.Fatalf("回收让路应保留原失败次数，期望 %d，实得 %d", failures, got)
			}
			if mode != "同步完成" {
				Recycling.scan()
				if len(backgrounds.queue) != 1 || !backgrounds.run(<-backgrounds.queue) {
					t.Fatal("排队的业务应阻止再次安排回收")
				}
			}
			if calls != 1 || p.Heartbeat() == 1 || backgrounds.busy(p.Key()) {
				t.Fatalf("业务应只执行一次并刷新离线缓存，calls=%d", calls)
			}
			Options.MemoryPlayer = 2000
			Recycling.scan()
			if failures == 0 {
				if len(backgrounds.queue) != 0 {
					t.Fatal("首次回收让路后不能绕过回收阈值立即重试")
				}
			} else if len(backgrounds.queue) != 1 || !backgrounds.run(<-backgrounds.queue) || p.Updater != nil || p.ReleaseTimes.Load() != failures {
				t.Fatal("已有失败记录的玩家应继续重试，卸载成功不增加失败次数")
			}
		})
	}
}

func TestBackgroundBusyRetryReservesQuota(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	p.ReleaseTimes.Store(1)
	Options.MemoryPlayer, Options.MemoryRelease = 1, 1
	recyclePlayer(t, 321, 2, false)
	if !Background(p.Uid(), func(*player.Player) error { return nil }).Async() {
		t.Fatal("业务投递失败")
	}
	Recycling.scan()
	if len(backgrounds.queue) != 1 || !backgrounds.run(<-backgrounds.queue) {
		t.Fatal("重试让路期间不能额外回收其他玩家")
	}
	if next := scanOne(t); next.p != p || !backgrounds.run(next) {
		t.Fatal("业务结束后应继续重试原玩家")
	}
}

func TestBackgroundSyncRegisteredBeforeLock(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	Options.MemoryPlayer, Options.MemoryRelease = 0, 1
	p.Lock()
	done := make(chan error, 1)
	go func() {
		done <- Background(p.Uid(), func(*player.Player) error { return nil }).Submit()
	}()
	deadline := time.Now().Add(time.Second)
	for !backgrounds.busy(p.Key()) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	Recycling.scan()
	waiting := backgrounds.busy(p.Key()) && Shutdown.Occupied.Get() == 1
	p.Unlock()
	if err := <-done; err != nil || !waiting || len(backgrounds.queue) != 0 || backgrounds.busy(p.Key()) {
		t.Fatalf("等锁前应登记，执行结束后应归还，err=%v", err)
	}
}

func TestAcquireAfterUnloadStarted(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	// 模拟回收已通过最后一次复查，业务拿到了旧指针，尚未取得玩家锁。
	p.Lock()
	waiting := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		current, err := acquire(p.Uid(), false, func(old *player.Player) error {
			close(waiting)
			old.Lock()
			return nil
		})
		if err == nil {
			if cached, ok := manage.Load(p.Key()); !ok || cached != current || current == p {
				t.Error("等锁期间旧实例已卸载，应取得管理器中的新实例")
			}
			current.Unlock()
		}
		done <- err
	}()
	<-waiting
	err := released(p)
	p.Unlock()
	if got := <-done; err != nil || got != nil {
		t.Fatalf("卸载失败或未能接手新实例，release=%v acquire=%v", err, got)
	}
}

func TestBackgroundAsyncPanicClearsRegistration(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	b := Background(p.Uid(), func(*player.Player) error { panic("async") })
	if !b.Async() || backgrounds.run(<-backgrounds.queue) {
		t.Fatal("异步任务应入队并报告执行失败")
	}
	if backgrounds.busy(p.Key()) || Shutdown.Occupied.Get() != 0 || !p.TryLock() {
		t.Fatal("panic 后必须清理业务登记、在途计数并释放玩家锁")
	}
	p.Unlock()
}

func TestBackgroundDoesNotExtendSession(t *testing.T) {
	for _, status := range []int32{player.StatusConnected, player.StatusDisconnect} {
		p, _ := heartbeatPlayer(t, status)
		if err := Background(p.Uid(), func(*player.Player) error { return nil }).Submit(); err != nil {
			t.Fatal(err)
		}
		if p.Heartbeat() != 1 {
			t.Fatal("后台访问不得延长在线心跳或掉线宽限时间")
		}
	}
}

func TestFlushWaitsForAcceptedBackground(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	Options.FlushTimeout = 2 * time.Second
	Options.MemoryPlayer, Options.MemoryRelease = 0, 1
	Recycling.scan()
	ran := make(chan struct{})
	b := Background(p.Uid(), func(*player.Player) error {
		close(ran)
		return nil
	})
	if !b.Async() || Shutdown.Occupied.Get() != 1 {
		t.Fatal("异步业务须在入队前登记")
	}
	done, ok := Shutdown.Flush()
	if !ok {
		t.Fatal("未启动停服")
	}
	b.Handle(func(*player.Player) error { t.Error("停服期间不能接受新业务"); return nil })
	if b.Async() || Shutdown.Occupied.Get() != 1 {
		t.Fatal("停服时应拒绝新的异步业务")
	}
	select {
	case <-done:
		t.Fatal("不能跳过已接收的排队业务")
	case <-time.After(20 * time.Millisecond):
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	backgrounds.wg.Add(1)
	go backgrounds.process(ctx)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("停服等待超时")
	}
	select {
	case <-ran:
	default:
		t.Fatal("已接收的业务没有执行")
	}
	if Shutdown.Status() != ShutdownStatusSuccess || Shutdown.Occupied.Get() != 0 || p.ReleaseTimes.Load() != 0 || p.Updater != nil {
		t.Fatal("积压回收任务应跳过，已接收业务执行完后由停服执行池释放一次")
	}
}
