package players

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/players/inbox"
	"github.com/hwcer/yyds/players/player"
)

// TestRecyclingPostNeverBlocks 🔴 投递**绝不能阻塞** daemon。
//
// 这是执行池存在的全部意义:daemon 是单协程,它一卡,心跳判定、掉线判定、回收判定全部顺延。
// 队列满时正确的反应是放弃本轮投递 —— 那些玩家的状态没变,下一个 tick 会重新收集到。
func TestRecyclingPostNeverBlocks(t *testing.T) {
	r := backgroundPool{queue: make(chan *background, 2)} //故意不起 worker:投满两个之后就该拒

	post := func(id uint64) bool {
		return r.post(backgroundWithPlayer(player.New(testUid(id), false), heartbeat, flushInbox))
	}
	if !post(90) || !post(91) {
		t.Fatal("队列没满就拒绝投递")
	}
	done := make(chan bool, 1)
	go func() { done <- post(92) }()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("队列已满却报告投递成功,任务会被静默丢弃")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("投递被阻塞了:daemon 绝不能卡在这里")
	}
}

// TestRecyclingPostWithoutPool 没起 daemon 时(单元测试 / 无玩家容器的服务)投递应当报失败,
// 而不是往 nil channel 上一送就永久阻塞。
func TestRecyclingPostWithoutPool(t *testing.T) {
	var r backgroundPool

	done := make(chan bool, 1)
	go func() { done <- r.post(backgroundWithPlayer(player.New(testUid(92), false), heartbeat, flushInbox)) }()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("没有执行池时不该报告投递成功")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("往 nil channel 投递被永久阻塞")
	}
}

func TestRecyclingReservationLifecycle(t *testing.T) {
	backgrounds.queue = make(chan *background, 1)
	t.Cleanup(backgrounds.stop)
	r := &backgrounds
	work := make(scanTasks)
	p := player.New(testUid(95), false)
	other := player.New(testUid(96), false)
	if !work.release(p) || !work.release(p) || len(r.queue) != 1 {
		t.Fatal("重复投递应复用已有登记")
	}
	if work.release(other) {
		t.Fatal("队列满时应拒绝新任务")
	}
	if _, ok := r.pending.Load(other); ok {
		t.Fatal("入队失败应撤销登记")
	}
	task := <-r.queue
	p.KeepAlive(0)
	if !r.run(task) || !work.release(p) || len(r.queue) != 1 {
		t.Fatal("条件失效应归还名额，允许重新投递")
	}
	r.stop()
	if _, ok := r.pending.Load(p); ok || r.queue != nil {
		t.Fatal("停止执行池应清空积压任务及其登记")
	}
}

func TestRecyclingRunningTaskReservesQuota(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	Options.MemoryPlayer, Options.MemoryRelease, Options.ReleaseBatch = 2, 1, 1
	recyclePlayer(t, 321, 2, false)
	recyclePlayer(t, 322, 3, false)
	started, resume := make(chan struct{}), make(chan struct{})
	p.Updater.On(updater.EventTypeReset, func(*updater.Updater) bool {
		close(started)
		<-resume
		return false
	})
	task := scanOne(t)
	done := make(chan bool, 1)
	go func() { done <- backgrounds.run(task) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		close(resume)
		<-done
		t.Fatal("回收任务未开始执行")
	}
	Recycling.scan()
	close(resume)
	if !<-done || len(backgrounds.queue) != 0 {
		t.Fatal("执行中的任务仍应占用回收名额")
	}
}

// 单个任务 panic 后，执行池仍能消费后续任务，并清理失败任务的登记。
func TestRecyclingTaskRunRecovers(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusOffline)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	backgrounds.wg.Add(1)
	go backgrounds.process(ctx)

	failing := backgroundWithPlayer(p, func(*player.Player) error { panic("boom") })
	done := make(chan struct{})
	next := backgroundWithPlayer(newInboxPlayer(testUid(96)), func(*player.Player) error {
		close(done)
		return nil
	})
	if !backgrounds.post(failing) || !backgrounds.post(next) {
		t.Fatal("后台任务投递失败")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("panic 之后执行池应继续消费后续任务")
	}
	if _, ok := backgrounds.pending.Load(p); ok || !p.TryLock() {
		t.Fatal("panic 后应清理登记并归还玩家锁")
	}
	p.Unlock()
}

// TestFlushAllEmpty 停服专用的并行调度:空列表直接返回,不能起协程也不能卡住。
func TestFlushAllEmpty(t *testing.T) {
	done := make(chan struct{})
	go func() { flushAll(nil, time.Time{}); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("空列表卡住了")
	}
}

// 取消与任务同时就绪，不能再执行队列里的任务。
func TestRecyclingProcessStopsWithoutDraining(t *testing.T) {
	queue := make(chan *background, 1)
	r := backgroundPool{queue: queue}
	r.post(backgroundWithPlayer(newInboxPlayer(testUid(91)), func(*player.Player) error { t.Error("取消后不应再执行任务"); return nil }))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.wg.Add(1)
	done := make(chan struct{})
	go func() { r.process(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("取消后执行池未退出")
	}
	if len(queue) != 1 {
		t.Fatal("已取消的执行池不应继续取任务")
	}
	r.stop()
}

// 注册表没有反注册接口，重复运行测试时只注册一次。
const testMigrateEvent updater.EventType = -252

var registerMigrateEvent = sync.OnceFunc(func() {
	inbox.On(testMigrateEvent, func(*updater.Updater, ...int64) int64 { return 0 })
})

// 心跳、信箱和回收按实例去重，普通心跳不占回收额度。
func TestRecyclingWaitsForBusyPlayer(t *testing.T) {
	p, _ := heartbeatPlayer(t, player.StatusNone)
	Options.MemoryPlayer, Options.MemoryRelease = 1, 1
	p.KeepAlive(0)
	Emit(p, testQueued)
	task := scanOne(t)
	if task.finish != nil {
		t.Fatal("应调度普通信箱任务")
	}
	p.Lock()
	done := make(chan bool, 1)
	go func() { done <- backgrounds.run(task) }()
	select {
	case <-done:
		p.Unlock()
		t.Fatal("玩家锁忙时应等待")
	case <-time.After(20 * time.Millisecond):
	}
	other := recyclePlayer(t, 321, 1, false)
	Recycling.scan()
	Recycling.scan()
	p.Unlock()
	if !<-done || p.Inbox.Pending() {
		t.Fatal("解锁后应在原任务中消费信箱")
	}
	if len(backgrounds.queue) != 1 || (<-backgrounds.queue).p != other {
		t.Fatal("信箱等锁时不得重复入队，也不能占用其他玩家的回收额度")
	}
	if _, ok := backgrounds.pending.Load(p); ok {
		t.Fatal("心跳完成后应撤销登记")
	}
}

func TestShutdownFlushWaitsForPlayer(t *testing.T) {
	reset(t)
	newManage()
	p := player.New(testUid(95), false)
	p.Lock()
	started := make(chan struct{})
	done := make(chan bool, 1)
	go func() {
		close(started)
		done <- flush(p) == nil
	}()
	<-started
	select {
	case <-done:
		p.Unlock()
		t.Fatal("停服保存不应跳过被占用的玩家锁")
	case <-time.After(20 * time.Millisecond):
	}
	p.Unlock()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("玩家解锁后应执行停服迁移")
		}
	case <-time.After(time.Second):
		t.Fatal("玩家解锁后停服迁移未完成")
	}
}

// 测试夹具使用固定的正 Unix 时间，避免零值时间影响监听冷却判断。
type testInboxEntity struct{ id string }

func (e *testInboxEntity) Id() string { return e.id }

func newInboxPlayer(id string) *player.Player {
	p := player.New(id, false)
	u := updater.Default.New(&testInboxEntity{id: id})
	u.Reset(time.Unix(1000, 0))
	p.Updater = u
	p.Inbox.Init(u)
	return p
}
