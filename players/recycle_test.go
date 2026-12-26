package players

import (
	"errors"
	"testing"

	"github.com/hwcer/gateway/gwcfg"
	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/players/player"
)

func recyclePlayer(t *testing.T, id uint64, heartbeat int64, retry bool) *player.Player {
	t.Helper()
	p := player.New(testUid(id), false)
	if err := p.Loading(false); err != nil {
		t.Fatal(err)
	}
	p.Status = player.StatusOffline
	p.KeepAlive(heartbeat)
	if retry {
		p.ReleaseTimes.Store(1)
	}
	manage.Store(p.Key(), p)
	return p
}

func TestRecycleNoneUnderLock(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusNone)
	Options.MemoryPlayer, Options.MemoryRelease, Options.ReleaseBatch = 1, 1, 1
	Recycling.scan()
	if p.Status != player.StatusNone || len(backgrounds.queue) != 0 {
		t.Fatal("未达到回收阈值时应保持初始状态")
	}

	Options.MemoryPlayer = 0
	p.Lock()
	task := scanOne(t)
	p.KeepAlive(0)
	p.Unlock()
	if !backgrounds.run(task) || p.Status != player.StatusNone || p.ReleaseTimes.Load() != 0 {
		t.Fatal("投递后心跳刷新应取消回收并保持初始状态")
	}

	p.KeepAlive(1)
	p.Updater.On(updater.EventTypeReset, func(*updater.Updater) bool {
		if p.Status != player.StatusOffline {
			t.Error("回收请求开始前应已转为离线")
		}
		return false
	})
	if !backgrounds.run(scanOne(t)) || p.Updater != nil || p.ReleaseTimes.Load() != 0 {
		t.Fatal("持锁复查通过后应正常回收")
	}
}

func TestRecycleNoneAfterLogin(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusNone)
	Options.MemoryPlayer, Options.MemoryRelease, Options.ReleaseBatch = 0, 1, 1
	task := scanOne(t)
	if p.Status != player.StatusNone {
		t.Fatal("投递回收任务不应改变首次登录前的状态")
	}
	meta := map[string]string{gwcfg.ServiceMetadataGateway: "1"}
	if err := Login(p.Uid(), false, meta, func(*player.Player) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !backgrounds.run(task) || !p.Connected() || p.ReleaseTimes.Load() != 0 {
		t.Fatal("玩家已登录，排队中的回收任务应失效")
	}
	if _, ok := backgrounds.pending.Load(p); ok {
		t.Fatal("失效的任务应撤销回收登记")
	}
}

func TestRecycleBacklog(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	Options.MemoryPlayer, Options.MemoryRelease, Options.ReleaseBatch = 0, 1, 1
	Options.ReleaseLimit = 3
	p.Updater.On(testHandled, func(*updater.Updater) bool {
		Emit(p, testQueued)
		return true
	})
	Emit(p, testQueued)
	for range 3 {
		Recycling.scan()
	}
	if len(backgrounds.queue) != 1 {
		t.Fatalf("同一玩家只能排队一次，实际积压 %d 个任务", len(backgrounds.queue))
	}
	if backgrounds.run(<-backgrounds.queue) || p.ReleaseTimes.Load() != 1 || !p.Inbox.Pending() {
		t.Fatal("积压期间只能消耗一次释放机会，新增事件留待下一轮")
	}
	if task := scanOne(t); task.p != p || task.finish == nil {
		t.Fatal("失败后下一轮应重新投递回收任务")
	}
}

func TestRecycleBusyRetryStillRunsWork(t *testing.T) {
	p, bulk := heartbeatPlayer(t, player.StatusOffline)
	Options.MemoryPlayer, Options.MemoryRelease = 1, 1
	other := recyclePlayer(t, 321, 2, false)
	p.ReleaseTimes.Store(1)
	handled := 0
	p.Updater.On(testHandled, func(u *updater.Updater) bool {
		handled++
		u.BulkWrite()
		return true
	})
	for round := 1; round <= 3; round++ {
		Emit(p, testQueued)
		if !Background(p.Uid(), func(*player.Player) error { return nil }).Async() {
			t.Fatal("业务入队失败")
		}
		Recycling.scan()
		if len(backgrounds.queue) != 2 || !backgrounds.run(<-backgrounds.queue) {
			t.Fatal("业务占用时仍应投递一个普通工作任务")
		}
		// 业务已退出，普通任务仍在排队。待重试玩家必须继续占用名额。
		Recycling.scan()
		if len(backgrounds.queue) != 1 {
			t.Fatal("不能重复投递，或因重试让路而额外回收其他玩家")
		}
		task := <-backgrounds.queue
		if task.p != p || task.finish != nil || !backgrounds.run(task) {
			t.Fatal("普通工作应单独执行，不附加卸载")
		}
		if handled != round || bulk.calls != round || p.Inbox.Pending() || p.ReleaseTimes.Load() != 1 || p.Updater == nil {
			t.Fatalf("第 %d 轮处理 %d 次，提交 %d 次，失败次数 %d", round, handled, bulk.calls, p.ReleaseTimes.Load())
		}
	}
	if task := scanOne(t); task.p != p || !backgrounds.run(task) || p.Updater != nil || other.Updater == nil {
		t.Fatal("空闲后应恢复原玩家的回收重试")
	}
}

func TestRecycleLosesEligibilityAfterQueue(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	Options.MemoryPlayer, Options.MemoryRelease = 0, 1
	p.ReleaseTimes.Store(1)
	Emit(p, testQueued)
	task := scanOne(t)
	if task.finish == nil || !Background(p.Uid(), func(*player.Player) error { return nil }).Async() {
		t.Fatal("应先投递组合回收任务，再投递业务")
	}
	if !backgrounds.run(task) || p.Inbox.Pending() || p.Updater == nil || p.ReleaseTimes.Load() != 1 {
		t.Fatal("取锁时回收让路，应保留信箱消费和原失败次数")
	}
	if !backgrounds.run(<-backgrounds.queue) {
		t.Fatal("后续业务执行失败")
	}
}

func TestRecycleBatchOnlyLimitsUnload(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	p.ReleaseTimes.Store(1)
	q := recyclePlayer(t, 321, 2, true)
	Options.ReleaseBatch = 1
	Emit(p, testQueued)
	Emit(q, testQueued)
	Recycling.scan()
	if len(backgrounds.queue) != 2 {
		t.Fatal("两个玩家各投递一次，回收额度只限制卸载")
	}
	first, second := <-backgrounds.queue, <-backgrounds.queue
	if first.p != p || first.finish == nil || second.p != q || second.finish != nil {
		t.Fatal("仅选中回收的玩家应附加卸载")
	}
	if !backgrounds.run(first) || !backgrounds.run(second) || p.Updater != nil || q.Updater == nil || q.Inbox.Pending() || q.ReleaseTimes.Load() != 1 {
		t.Fatal("未选中回收的玩家仍应消费信箱并保留失败次数")
	}
}

func TestRecycleReservedQuota(t *testing.T) {
	for _, name := range []string{"积压", "重试", "踢出", "快照中已释放"} {
		t.Run(name, func(t *testing.T) {
			p, _ := heartbeatPlayer(t, player.StatusOffline)
			Options.MemoryPlayer, Options.MemoryRelease, Options.ReleaseBatch = 2, 1, 3
			a := recyclePlayer(t, 321, 2, false)
			b := recyclePlayer(t, 322, 3, false)
			switch name {
			case "积压":
				Options.ReleaseBatch = 1
			case "重试":
				p.ReleaseTimes.Store(1)
			case "踢出":
				p.Status = player.StatusTerminated
			case "快照中已释放":
				p.Status = player.StatusReleased
				Recycling.scan()
				if len(backgrounds.queue) != 0 {
					t.Fatal("已释放的快照项不应导致额外回收")
				}
				return
			}
			for range 3 {
				Recycling.scan()
			}
			if len(backgrounds.queue) != 1 {
				t.Fatalf("只需释放一人，实际投递 %d 个任务", len(backgrounds.queue))
			}
			task := <-backgrounds.queue
			if task.p != p || !backgrounds.run(task) || p.Updater != nil || a.Updater == nil || b.Updater == nil {
				t.Fatal("应只释放已安排的玩家")
			}
			if _, ok := backgrounds.pending.Load(p); ok {
				t.Fatal("回收成功后仍持有玩家")
			}
		})
	}
}

func TestRecycleRetryBelowThreshold(t *testing.T) {
	for _, failure := range []string{"信箱", "写入"} {
		t.Run(failure, func(t *testing.T) {
			p, b := heartbeatPlayer(t, player.StatusOffline)
			Options.MemoryPlayer, Options.MemoryRelease, Options.ReleaseBatch = 1, 2, 2
			Options.ReleaseLimit = 3
			other := recyclePlayer(t, 321, 2, false)
			waiting := recyclePlayer(t, 322, 3, false)
			if failure == "信箱" {
				p.Updater.On(testHandled, func(*updater.Updater) bool {
					Emit(p, testQueued)
					return true
				})
				Emit(p, testQueued)
			} else {
				b.err = errors.New("首次写入失败")
				p.Updater.On(updater.EventTypeReset, func(u *updater.Updater) bool {
					u.BulkWrite()
					return false
				})
			}
			Recycling.scan()
			if len(backgrounds.queue) != 2 {
				t.Fatalf("首批应投递两个任务，实际 %d", len(backgrounds.queue))
			}
			backgrounds.run(<-backgrounds.queue)
			backgrounds.run(<-backgrounds.queue)
			if other.Updater != nil || p.ReleaseTimes.Load() != 1 || p.Updater == nil {
				t.Fatal("首次回收应有一人成功，一人等待重试")
			}
			b.err = nil
			for i := 2; i <= Options.ReleaseLimit && p.Updater != nil; i++ {
				task := scanOne(t)
				if task.p != p || task.finish == nil {
					t.Fatal("低于触发阈值后只应继续释放上轮失败的玩家")
				}
				backgrounds.run(task)
			}
			if p.Updater != nil || waiting.ReleaseTimes.Load() != 0 || waiting.Updater == nil {
				t.Fatal("重试应完成释放，不得顺带回收其他候选玩家")
			}
			if failure == "写入" && b.calls != 2 {
				t.Fatalf("未补写失败批次，写入次数 %d", b.calls)
			}
		})
	}
}

func TestRecycleRotatesPendingPlayers(t *testing.T) {
	first, _ := heartbeatPlayer(t, player.StatusOffline)
	Options.MemoryPlayer, Options.MemoryRelease, Options.ReleaseBatch = 0, 1, 1
	// 两组各有两人，心跳相同。每组第一个任务暂不执行。
	second := recyclePlayer(t, 321, 1, false)
	retry := recyclePlayer(t, 322, 1, true)
	last := recyclePlayer(t, 323, 1, true)
	var waiting []*background
	for i, want := range []*player.Player{first, retry, second, last} {
		task := scanOne(t)
		if task.p != want {
			t.Fatalf("第 %d 轮投递 %s，期望 %s", i+1, task.p.Key(), want.Key())
		}
		if i < 2 {
			waiting = append(waiting, task)
			continue
		}
		backgrounds.run(task)
	}
	Recycling.scan()
	if len(backgrounds.queue) != 0 || first.ReleaseTimes.Load() != 0 || retry.ReleaseTimes.Load() != 1 || second.Updater != nil || last.Updater != nil {
		t.Fatal("等待中的任务不应重复投递或阻止其余玩家释放")
	}
	for _, task := range waiting {
		if !backgrounds.run(task) {
			t.Fatal("等待中的任务应能继续执行")
		}
	}
}

func TestRecycleQueueFullKeepsTurn(t *testing.T) {
	first, _ := heartbeatPlayer(t, player.StatusOffline)
	Options.MemoryPlayer, Options.MemoryRelease, Options.ReleaseBatch = 0, 1, 4
	retry := recyclePlayer(t, 321, 2, true)
	second := recyclePlayer(t, 322, 3, false)
	backgrounds.queue = make(chan *background, 1)
	for _, want := range []*player.Player{first, retry, second} {
		task := scanOne(t)
		if task.p != want {
			t.Fatalf("队列满后应从 %s 继续，实际 %s", want.Key(), task.p.Key())
		}
		backgrounds.run(task)
	}
}

func TestRecycleSharesBatch(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		first, retry, wantFirst, wantRetry int
	}{
		{"平分", 4, 4, 2, 2},
		{"首次补足", 4, 1, 3, 1},
		{"重试补足", 1, 4, 1, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			heartbeatPlayer(t, player.StatusOffline)
			backgrounds.queue = make(chan *background, tc.first+tc.retry)
			Options.MemoryPlayer, Options.MemoryRelease, Options.ReleaseBatch = 0, 1, 4
			for i := 1; i < tc.first+tc.retry; i++ {
				recyclePlayer(t, uint64(320+i), int64(i+1), i >= tc.first)
			}
			Recycling.scan()
			var first, retry int
			for len(backgrounds.queue) > 0 {
				if (<-backgrounds.queue).p.ReleaseTimes.Load() > 0 {
					retry++
				} else {
					first++
				}
			}
			if first != tc.wantFirst || retry != tc.wantRetry {
				t.Fatalf("首次 %d，重试 %d", first, retry)
			}
		})
	}
}
