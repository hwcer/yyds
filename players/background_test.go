package players

import (
	"slices"
	"testing"

	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/errors"
	"github.com/hwcer/yyds/players/player"
)

func TestBackgroundMultipleCallbacks(t *testing.T) {
	p, bulk := heartbeatPlayer(t, player.StatusConnected)
	var got []string
	record := func(step string) {
		t.Helper()
		if p.TryLock() {
			p.Unlock()
			t.Fatalf("%s 未持有玩家锁", step)
		}
		got = append(got, step)
	}
	for event, name := range map[updater.EventType]string{
		updater.EventTypeReset:   "reset",
		updater.EventTypeSuccess: "submit",
		updater.EventTypeRelease: "release",
	} {
		p.Updater.On(event, func(*updater.Updater) bool {
			record(name)
			return true
		})
	}
	work := func(name string) player.Handle {
		return func(current *player.Player) error {
			if current != p {
				t.Fatal("工作回调应使用同一个玩家")
			}
			record(name)
			current.BulkWrite()
			return nil
		}
	}
	bs := Background(p.Uid(), work("first"))
	bs.Handle(work("second"), work("third"))
	bs.Handle(work("fourth"))
	if len(got) != 0 || bulk.calls != 0 {
		t.Fatal("提交前不应启动请求或执行回调")
	}
	if err := bs.Submit(); err != nil {
		t.Fatal(err)
	}
	if err := bs.Submit(); err != nil {
		t.Fatal(err)
	}
	want := []string{"reset", "first", "second", "third", "fourth", "submit", "release"}
	if !slices.Equal(got, want) || bulk.calls != 1 {
		t.Fatalf("执行顺序 %v，写入 %d 次", got, bulk.calls)
	}
	if !p.TryLock() {
		t.Fatal("请求结束后没有解锁")
	}
	p.Unlock()
}

func TestBackgroundBoundPlayerCycle(t *testing.T) {
	p, bulk := heartbeatPlayer(t, player.StatusOffline)
	// 同 UID 的新实例不能接手已经绑定到旧实例的任务。
	manage.Store(p.Key(), player.New(p.Uid(), false))
	var got []string
	record := func(step string) {
		t.Helper()
		if p.TryLock() {
			p.Unlock()
			t.Fatalf("%s 未持有原实例的玩家锁", step)
		}
		got = append(got, step)
	}
	for event, step := range map[updater.EventType]string{
		updater.EventTypeReset:   "reset",
		updater.EventTypeSuccess: "submit",
		updater.EventTypeRelease: "release",
	} {
		p.Updater.On(event, func(*updater.Updater) bool {
			record(step)
			return false
		})
	}
	b := backgroundWithPlayer(p, func(current *player.Player) error {
		if current != p {
			t.Fatal("不应按 UID 重新取玩家")
		}
		record("work")
		current.BulkWrite()
		return nil
	})
	b.check = func(*background) error { record("check"); return nil }
	b.finish = func(*player.Player) error { record("finish"); return nil }
	if err := b.Submit(); err != nil {
		t.Fatal(err)
	}
	if err := b.Submit(); err != nil {
		t.Fatal(err)
	}
	want := []string{"check", "reset", "work", "submit", "release", "finish"}
	if !slices.Equal(got, want) || bulk.calls != 1 || p.ReleaseTimes.Load() != 0 {
		t.Fatalf("执行顺序 %v，提交 %d 次，释放失败 %d 次", got, bulk.calls, p.ReleaseTimes.Load())
	}
	if !p.TryLock() {
		t.Fatal("收尾完成后没有解锁")
	}
	p.Unlock()
}

func TestBackgroundFailure(t *testing.T) {
	fail := errors.New("工作失败")
	for _, tc := range []struct {
		name string
		work player.Handle
	}{
		{"回调返回错误", func(*player.Player) error { return fail }},
		{"Updater 出错", func(p *player.Player) error { p.Error = fail; return nil }},
		{"回调 panic", func(*player.Player) error { panic("boom") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := heartbeatPlayer(t, player.StatusConnected)
			submits, releases := 0, 0
			p.Updater.On(updater.EventTypeSubmit, func(*updater.Updater) bool {
				submits++
				return true
			})
			p.Updater.On(updater.EventTypeRelease, func(*updater.Updater) bool {
				releases++
				return true
			})
			bs := Background(p.Uid(), tc.work)
			bs.Handle(func(*player.Player) error {
				t.Fatal("出错后不应继续执行回调")
				return nil
			})
			err := bs.Submit()
			if err == nil || releases != 1 || submits != 0 || p.Error != nil || p.ReleaseTimes.Load() != 0 {
				t.Fatalf("失败收尾错误 err=%v release=%d submit=%d", err, releases, submits)
			}
			if !p.TryLock() {
				t.Fatal("失败后没有解锁")
			}
			p.Unlock()
			if err := bs.Submit(); err != nil || releases != 1 {
				t.Fatal("重复提交不应重放失败的批次")
			}
			task := backgroundWithPlayer(p, tc.work)
			task.finish = released
			if err := task.Submit(); err == nil || p.ReleaseTimes.Load() != 1 || releases != 2 {
				t.Fatalf("释放业务失败应只计一次，err=%v failures=%d", err, p.ReleaseTimes.Load())
			}
		})
	}
}

func TestBackgroundLoadsOfflinePlayer(t *testing.T) {
	shutdownReset(t)
	newManage()
	online := Online()
	for _, uid := range []string{testUid(321), testUid(322)} {
		var cached *player.Player
		if uid == testUid(322) {
			if err := Load(uid, true, func(p *player.Player) error {
				cached = p
				if p.Loaded() {
					t.Fatal("测试前置应为懒加载玩家")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		submits, releases := 0, 0
		bs := Background(uid)
		bs.Handle(func(p *player.Player) error {
			if p.Uid() != uid || !p.Loaded() || p.Connected() || (cached != nil && cached != p) {
				t.Fatal("后台请求应整档加载离线玩家，已有实例应就地转正")
			}
			p.Updater.On(updater.EventTypeSuccess, func(*updater.Updater) bool {
				submits++
				return false
			})
			p.Updater.On(updater.EventTypeRelease, func(*updater.Updater) bool {
				releases++
				return false
			})
			p.BulkWrite()
			return nil
		})
		if cached == nil {
			if _, ok := manage.Load(uid); ok {
				t.Fatal("收集工作时不应创建离线玩家")
			}
		} else if cached.Loaded() {
			t.Fatal("收集工作时不应将懒加载玩家转正")
		}
		err := bs.Submit()
		if err != nil || submits != 1 || releases != 1 || Online() != online {
			t.Fatalf("离线请求执行错误 err=%v submit=%d release=%d online=%d", err, submits, releases, Online())
		}
	}
}

func TestBackgroundRejectsTerminatedPlayer(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusTerminated)
	bs := Background(p.Uid(), func(*player.Player) error {
		t.Fatal("被踢下线的玩家不应进入工作回调")
		return nil
	})
	if err := bs.Submit(); err != errors.ErrNotOnline {
		t.Fatalf("应返回玩家不可用，实得 %v", err)
	}
}

func TestBackgroundNextBatch(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusConnected)
	bs := Background(p.Uid())
	var got []int
	bs.Handle(func(*player.Player) error {
		got = append(got, 1)
		bs.Handle(func(*player.Player) error {
			got = append(got, 2)
			return nil
		})
		return nil
	})
	if err := bs.Submit(); err != nil || !slices.Equal(got, []int{1}) {
		t.Fatalf("首轮只应执行提交时已有的工作，got=%v err=%v", got, err)
	}
	if err := bs.Submit(); err != nil || !slices.Equal(got, []int{1, 2}) {
		t.Fatalf("下一轮应只执行新追加的工作，got=%v err=%v", got, err)
	}
}
