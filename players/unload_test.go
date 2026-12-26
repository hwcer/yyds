package players

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/players/player"
)

// Player.Unload 仅供 daemon 回收:非 StatusReleased 一律拒绝、什么都不做。
// 业务层在正常状态下误调用,Updater 被抽走后本次 handler 与框架收尾当场 nil panic,
// 对象还留在 Manage 里成了在线的空壳——所以必须报错而不是照做。
func TestPlayerUnloadRequiresReleased(t *testing.T) {
	p := player.New(testUid(9), false)
	p.Updater = updater.Default.New(p)

	if err := p.Unload(); err == nil {
		t.Fatal("非 Released 状态 Unload 必须报错")
	}
	if p.Updater == nil {
		t.Fatal("被拒绝的 Unload 不得拆掉 Updater")
	}

	atomic.StoreInt32(&p.Status, player.StatusReleased)
	if err := p.Unload(); err != nil {
		t.Fatalf("Released 状态 Unload 应成功: %v", err)
	}
	if p.Updater != nil || p.Times != nil || p.Emitter != nil || p.Inbox.Pending() || p.Condition != nil {
		t.Fatal("Unload 后 Updater 与组件必须一起拆掉(createComponents 以 Times 判已建)")
	}
}

func TestFlushRejectsReleasedWithActiveUpdater(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusReleased)
	u := p.Updater
	if err := flush(p); !errors.Is(err, ErrNotReleasable) {
		t.Fatalf("尚未卸载的 Released 玩家应拒绝释放，实际 %v", err)
	}
	Options.FlushTimeout = time.Second
	Options.FlushRetryInterval = 2 * time.Second
	withFlushClock(t, func(t *testing.T) {
		if !flushXX(t) || Shutdown.Status() != ShutdownStatusFailed {
			t.Fatalf("未卸载的玩家不能算作保存成功，状态 %v", Shutdown.Status())
		}
	})
	rep := Shutdown.Report()
	if rep == nil || rep.Released != 0 || rep.Remaining != 1 || len(rep.Failed) != 1 || rep.Failed[0].Uid != p.Uid() {
		t.Fatalf("应记录未卸载玩家的失败明细，实际 %+v", rep)
	}
	if current, ok := manage.Load(p.Key()); !ok || current != p || p.Updater != u {
		t.Fatal("应保留原玩家及 Updater")
	}
}

func TestInboxSurvivesFailedUnload(t *testing.T) {
	shutdownReset(t)
	registerMigrateEvent()
	b := &resetBulk{err: errors.New("写入失败")}
	m := updater.New()
	m.Config.BulkWrite = func(*updater.Updater) updater.BulkWrite { return b }
	p := player.New(testUid(99), false)
	p.Updater = m.New(p)
	if err := p.Loading(true); err != nil {
		t.Fatal(err)
	}
	Emit(p, testMigrateEvent)
	p.BulkWrite()
	atomic.StoreInt32(&p.Status, player.StatusReleased)
	if err := p.Unload(); err != b.err {
		t.Fatalf("首次卸载应返回写入错误，实得 %v", err)
	}
	if !p.Inbox.Pending() {
		t.Fatal("卸载失败应保留原信箱和待处理事件")
	}
	b.err = nil
	if err := p.Unload(); err != nil {
		t.Fatal(err)
	}
	if p.Inbox.Pending() {
		t.Fatal("重试卸载成功后应清空信箱")
	}
}

// daemon 的快照可能仍持有正在卸载的玩家。扫描不能等待玩家锁，旧任务也不能使用已卸载的 Updater。
func TestInboxScanDuringUnload(t *testing.T) {
	reset(t)
	newManage()
	registerMigrateEvent()
	oldMemory := playersMemory.Load()
	t.Cleanup(func() {
		playersMemory.Store(oldMemory)
	})
	backgrounds.queue = make(chan *background, 2)
	t.Cleanup(backgrounds.stop)
	Recycling = recycling{}
	p := player.New(testUid(97), false)
	if err := p.Loading(true); err != nil {
		t.Fatal(err)
	}
	p.KeepAlive(0)
	Emit(p, testMigrateEvent)
	manage.Store(p.Key(), p)
	p.Lock()
	Recycling.scan()
	p.Unlock()
	if len(backgrounds.queue) != 1 {
		t.Fatal("玩家锁忙时扫描也应发现待处理事件并投递任务")
	}
	task := <-backgrounds.queue
	p.Lock()
	atomic.StoreInt32(&p.Status, player.StatusReleased)
	scanned := make(chan struct{})
	go func() {
		Recycling.scan()
		close(scanned)
	}()
	err := p.Unload()
	p.Unlock()
	<-scanned
	if err != nil {
		t.Fatal(err)
	}
	if p.Inbox.Pending() {
		t.Fatal("卸载应清空收件箱")
	}
	if !backgrounds.run(task) {
		t.Fatal("卸载前投递的任务应能安全结束")
	}
	p.Lock()
	Emit(p, testMigrateEvent)
	p.Unlock()
	if p.Inbox.Pending() {
		t.Fatal("卸载后不应再投递玩家事件")
	}
}
