package players

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hwcer/gateway/gwcfg"
	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/players/player"
)

// 收件箱监听注册一次，通过当前 Updater 的实例监听记录每个用例的派发。
const (
	testQueued  updater.EventType = -253
	testHandled updater.EventType = -254
)

var registerHeartbeatEvent = sync.OnceFunc(func() {
	Inbox(testQueued, func(u *updater.Updater, _ ...int64) int64 {
		u.Emit(testHandled)
		return 0
	})
})

func heartbeatPlayer(t *testing.T, status int32) (*player.Player, *resetBulk) {
	t.Helper()
	shutdownReset(t)
	newManage()
	registerHeartbeatEvent()
	oldOptions := Options
	memory, online := playersMemory.Load(), playersOnline.Load()
	t.Cleanup(func() {
		Options = oldOptions
		playersMemory.Store(memory)
		playersOnline.Store(online)
	})
	backgrounds.queue = make(chan *background, 4)
	t.Cleanup(backgrounds.stop)
	Recycling = recycling{}
	b := &resetBulk{}
	m := updater.New()
	m.Config.BulkWrite = func(*updater.Updater) updater.BulkWrite { return b }
	p := player.New(testUid(320), false)
	p.Updater = m.New(p)
	if err := p.Loading(false); err != nil {
		t.Fatal(err)
	}
	p.Status = status
	p.KeepAlive(1)
	manage.Store(p.Key(), p)
	return p, b
}

func scanOne(t *testing.T) *background {
	t.Helper()
	Recycling.scan()
	if len(backgrounds.queue) != 1 {
		t.Fatalf("本轮应只调度一次，实际 %d 次", len(backgrounds.queue))
	}
	return <-backgrounds.queue
}

func TestHeartbeatRequestCycle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int32
		want   []string
	}{
		{"断线", player.StatusConnected, []string{"reset", "disconnect", "inbox", "submit", "release"}},
		{"离线", player.StatusDisconnect, []string{"reset", "offline", "inbox", "submit", "release"}},
		{"到期", player.StatusConnected, []string{"reset", "disconnect", "offline", "deadline", "inbox", "submit", "release"}},
		{"停服", player.StatusConnected, []string{"reset", "disconnect", "offline", "inbox", "submit", "release"}},
		{"信箱", player.StatusNone, []string{"reset", "inbox", "submit", "release"}},
		{"回收", player.StatusOffline, []string{"reset", "inbox", "submit", "release"}},
		{"踢出", player.StatusTerminated, []string{"reset", "inbox", "submit", "release"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := heartbeatPlayer(t, tc.status)
			var got []string
			for event, name := range map[updater.EventType]string{
				updater.EventTypeReset: "reset", EventDisconnect: "disconnect",
				EventOffline: "offline", EventDeadline: "deadline", testHandled: "inbox",
				updater.EventTypeSuccess: "submit", updater.EventTypeRelease: "release",
			} {
				p.Updater.On(event, func(u *updater.Updater) bool {
					got = append(got, name)
					return true
				})
			}
			switch tc.name {
			case "到期":
				p.SetDeadline(1)
			case "回收":
				Options.MemoryPlayer, Options.MemoryRelease = 0, 1
			}
			if tc.name == "停服" || tc.name == "到期" {
				// 同步监听产生的新事件也应随本轮提交。
				p.Updater.On(EventOffline, func(*updater.Updater) bool {
					Emit(p, testQueued)
					return false
				})
			} else {
				Emit(p, testQueued)
			}
			if tc.name == "停服" {
				if !flushXX(t) || Shutdown.Status() != ShutdownStatusSuccess {
					t.Fatal("停服未能成功保存")
				}
			} else if !backgrounds.run(scanOne(t)) {
				t.Fatal("心跳任务执行失败")
			}
			if !slices.Equal(got, tc.want) || p.Inbox.Pending() {
				t.Fatalf("请求周期 %v，期望 %v，pending=%v", got, tc.want, p.Inbox.Pending())
			}
			if tc.name == "回收" || tc.name == "踢出" || tc.name == "停服" {
				if _, ok := manage.Load(p.Key()); ok || p.Updater != nil {
					t.Fatal("完整提交后应卸载并移出管理器")
				}
			}
		})
	}
}

func TestReleaseDefersNestedInbox(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusTerminated)
	calls := 0
	p.Updater.On(testHandled, func(*updater.Updater) bool {
		calls++
		if calls == 1 {
			Emit(p, testQueued)
		}
		return true
	})
	Emit(p, testQueued)
	if err := flush(p); err != ErrInboxPending || calls != 1 || !p.Inbox.Pending() || p.Status != player.StatusTerminated {
		t.Fatalf("首轮应保留嵌套事件，err=%v calls=%d status=%d", err, calls, p.Status)
	}
	if _, ok := manage.Load(p.Key()); !ok {
		t.Fatal("仍有事件时不能移出管理器")
	}
	if err := flush(p); err != nil || calls != 2 || p.Updater != nil {
		t.Fatalf("次轮应消费嵌套事件后卸载，err=%v calls=%d", err, calls)
	}
}

func TestReleaseLimitSharedByRecycleAndShutdown(t *testing.T) {
	p, b := heartbeatPlayer(t, player.StatusOffline)
	Options.MemoryPlayer, Options.MemoryRelease = 0, 1
	Options.ReleaseLimit = 3
	Options.FlushRetryInterval = time.Millisecond
	Options.FlushTimeout = time.Second
	var got []string
	for event, name := range map[updater.EventType]string{
		updater.EventTypeReset: "reset", testHandled: "inbox",
		updater.EventTypeSuccess: "submit", updater.EventTypeRelease: "release",
	} {
		p.Updater.On(event, func(u *updater.Updater) bool {
			got = append(got, name)
			if event == testHandled {
				u.BulkWrite()
				Emit(p, testQueued)
			}
			return true
		})
	}
	Emit(p, testQueued)
	for i := 1; i < Options.ReleaseLimit; i++ {
		if backgrounds.run(scanOne(t)) || int(p.ReleaseTimes.Load()) != i || !p.Inbox.Pending() {
			t.Fatalf("第 %d 次回收应保留玩家，次数 %d", i, p.ReleaseTimes.Load())
		}
	}
	if !flushXX(t) || Shutdown.Status() != ShutdownStatusSuccess {
		t.Fatal("停服应接续后台回收次数并完成释放")
	}
	want := slices.Repeat([]string{"reset", "inbox", "submit", "release"}, 3)
	if !slices.Equal(got, want) || b.calls != 3 || p.ReleaseTimes.Load() != 2 {
		t.Fatalf("请求周期 %v，写入 %d 次，释放失败 %d 次", got, b.calls, p.ReleaseTimes.Load())
	}
	if _, ok := manage.Load(p.Key()); ok || p.Updater != nil || p.Inbox.Pending() {
		t.Fatal("达到上限且保存成功后应卸载玩家并清空信箱")
	}
}

func TestReleaseTimesResetOnLogin(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	Options.MemoryPlayer, Options.MemoryRelease = 0, 1
	Options.ReleaseLimit = 2
	p.Updater.On(testHandled, func(*updater.Updater) bool {
		Emit(p, testQueued)
		return true
	})
	Emit(p, testQueued)
	task := scanOne(t)
	if !errors.Is(flush(p), ErrInboxPending) || p.ReleaseTimes.Load() != 1 {
		t.Fatal("首次释放应保留玩家并累计次数")
	}
	handle := func(*player.Player) error { return nil }
	if err := Login(p.Uid(), false, nil, handle); err == nil || p.ReleaseTimes.Load() != 1 {
		t.Fatal("登录失败不应清零")
	}
	meta := map[string]string{gwcfg.ServiceMetadataGateway: "1"}
	if err := Login(p.Uid(), false, meta, handle); err != nil || p.ReleaseTimes.Load() != 0 {
		t.Fatalf("成功登录应清零，err=%v 次数=%d", err, p.ReleaseTimes.Load())
	}
	if !backgrounds.run(task) || !backgrounds.run(scanOne(t)) || p.ReleaseTimes.Load() != 0 {
		t.Fatal("过期回收任务和普通心跳均不应计数")
	}
}

func TestReleaseLimitKeepsPlayerOnUnloadFailure(t *testing.T) {
	p, b := heartbeatPlayer(t, player.StatusOffline)
	Options.ReleaseLimit = 1
	// Submit 后产生待写入数据和新事件，让最后的 Unload 失败。
	p.Updater.On(updater.EventTypeRelease, func(u *updater.Updater) bool {
		u.BulkWrite()
		Emit(p, testQueued)
		return false
	})
	handled := 0
	p.Updater.On(testHandled, func(*updater.Updater) bool {
		handled++
		return true
	})
	b.err = errors.New("卸载写入失败")
	if err := flush(p); err != b.err || p.Status != player.StatusOffline || !p.Inbox.Pending() || p.ReleaseTimes.Load() != 1 {
		t.Fatalf("达到上限仍须保留卸载失败的玩家和信箱，err=%v status=%d", err, p.Status)
	}
	if current, ok := manage.Load(p.Key()); !ok || current != p {
		t.Fatal("卸载失败不能移出管理器")
	}
	b.err = nil
	if err := flush(p); err != nil || b.calls != 2 || handled != 1 || p.Updater != nil || p.ReleaseTimes.Load() != 1 {
		t.Fatalf("重试应补写残留并处理信箱，err=%v calls=%d handled=%d", err, b.calls, handled)
	}
}

func TestTriggerKeepsEventsOnResetFailure(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusConnected)
	p.Updater.On(updater.EventTypeReset, func(u *updater.Updater) bool {
		u.Error = errors.New("重置失败")
		return false
	})
	Emit(p, testQueued)
	backgrounds.run(scanOne(t))
	if !p.Connected() || !p.Inbox.Pending() || p.Error != nil || p.ReleaseTimes.Load() != 0 {
		t.Fatal("重置失败应跳过迁移、保留信箱并清理请求错误")
	}
	backgrounds.run(scanOne(t))
	if p.Status != player.StatusDisconnect || p.Inbox.Pending() {
		t.Fatal("下一轮应迁移状态并消费信箱")
	}
}

func TestReleaseRetriesWriteWithoutReplayingEvents(t *testing.T) {
	p, b := heartbeatPlayer(t, player.StatusConnected)
	Options.ReleaseLimit = 1
	b.err = errors.New("写入失败")
	disconnects, offlines, handled := 0, 0, 0
	p.Updater.On(EventDisconnect, func(u *updater.Updater) bool {
		disconnects++
		u.BulkWrite()
		Emit(p, testQueued)
		return true
	})
	p.Updater.On(EventOffline, func(*updater.Updater) bool {
		offlines++
		return true
	})
	p.Updater.On(testHandled, func(u *updater.Updater) bool {
		handled++
		u.BulkWrite()
		return true
	})
	if err := flush(p); err != b.err || b.calls != 1 || p.ReleaseTimes.Load() != 1 || p.Status != player.StatusOffline || p.Updater == nil {
		t.Fatalf("写入失败应保留离线玩家，err=%v calls=%d status=%d", err, b.calls, p.Status)
	}
	b.err = nil
	if err := flush(p); err != nil || b.calls != 2 || p.ReleaseTimes.Load() != 1 || disconnects != 1 || offlines != 1 || handled != 1 || p.Updater != nil {
		t.Fatalf("重试只应补写残留，err=%v calls=%d disconnect=%d offline=%d inbox=%d", err, b.calls, disconnects, offlines, handled)
	}
}

func TestHeartbeatRechecksTimeout(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusConnected)
	task := scanOne(t)
	p.KeepAlive(0)
	backgrounds.run(task)
	p.SetDeadline(1)
	task = scanOne(t)
	p.SetDeadline(0)
	backgrounds.run(task)
	if !p.Connected() {
		t.Fatal("执行前已恢复心跳或取消到期限制的玩家应保持在线")
	}
}
