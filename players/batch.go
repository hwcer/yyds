package players

import (
	"context"
	"time"

	"github.com/hwcer/cosgo/await"
	"github.com/hwcer/cosgo/scc"
	"github.com/hwcer/cosgo/values"
	"github.com/hwcer/logger"
	"github.com/hwcer/yyds/errors"
	"github.com/hwcer/yyds/players/player"
)

// ============================================================================
// 批量锁:同时取得多个玩家的操作权限
// ============================================================================
//
// 同步和异步批次共用取锁队列。全服只允许一批同时取锁，避免交叉取锁形成 ABBA。

var batchLock = make(chan struct{}, 1)

const batchTimeout = 5 * time.Second // 只限制等待批量操作资格的时间

// newBatch 在调用方协程上登记并执行同步批次。
func newBatch(uids []string, args any, handle player.LockerHandle, done ...func()) (any, error) {
	Shutdown.Occupied.Add()
	defer Shutdown.Occupied.Sub()
	if err := Available(); err != nil {
		return nil, err
	}
	return runBatch(uids, args, handle, done...)
}

// LockerAsync 投递前检查准入。返回 true 表示 Shutdown.Go 已登记，Flush 会等到 done 执行完毕。
func LockerAsync(uids []string, args any, handle player.LockerHandle, done ...func()) bool {
	if Available() != nil {
		return false
	}
	return Shutdown.Go(func(context.Context) {
		Shutdown.Occupied.Add()
		defer Shutdown.Occupied.Sub()
		if _, err := runBatch(uids, args, handle, done...); err != nil {
			logger.Alert("LockerAsync 执行失败:uids=%v,err=%v", uids, err)
		}
	})
}

// runBatch 只执行已准入的批次。Flush 允许其收尾，全局 SCC 取消时中止排队和取锁。
func runBatch(uids []string, args any, handle player.LockerHandle, done ...func()) (reply any, err error) {
	b := &batch{stop: scc.Default.Context.Done()}
	if err := b.enter(); err != nil {
		return nil, err
	}
	defer func() {
		<-batchLock
		if e := recover(); e != nil {
			reply, err = nil, values.Errorf(0, e)
		}
	}()

	// 先登记收尾，再逐个登记玩家清理。即使某个 Release panic，其他锁也会归还。
	defer b.finish()
	b.dict = make(map[string]*player.Player, len(uids))
	for _, uid := range uids {
		if b.cancelled() {
			return nil, errors.ErrServerClosed
		}
		if _, ok := b.dict[uid]; ok {
			continue
		}
		p, err := acquire(uid, false, b.lockPlayer)
		if err != nil {
			return nil, err
		}
		defer p.Unlock()
		// 等锁期间取消和锁释放可能同时发生，准备数据前再确认一次。
		if b.cancelled() {
			return nil, errors.ErrServerClosed
		}
		if err := prepare(p, true); err != nil {
			return nil, err
		}
		defer p.Release()
		if err := p.Reset(); err != nil {
			return nil, err
		}
		b.dict[uid] = p
	}
	if b.cancelled() {
		return nil, errors.ErrServerClosed
	}
	b.done = done
	return handle(b, args)
}

// batch 实现 player.Locker,完整契约见那个接口上的说明
type batch struct {
	dict map[string]*player.Player
	done []func()
	stop <-chan struct{}
}

func (b *batch) enter() error {
	select {
	case batchLock <- struct{}{}:
		return nil
	default:
	}
	timer := time.NewTimer(batchTimeout)
	defer timer.Stop()
	select {
	case batchLock <- struct{}{}:
		return nil
	case <-timer.C:
		return await.ErrTimeout // 保留原有排队超时错误
	case <-b.stop:
		return errors.ErrServerClosed
	}
}

func (b *batch) cancelled() bool {
	select {
	case <-b.stop:
		return true
	default:
		return false
	}
}

// lockPlayer 只在锁冲突时启动定时器，不另起可能在取消后才拿到锁的协程。
func (b *batch) lockPlayer(p *player.Player) error {
	if p.TryLock() {
		return nil
	}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-b.stop:
			return errors.ErrServerClosed
		case <-tick.C:
			if p.TryLock() {
				return nil
			}
		}
	}
}

// finish 全部玩家归还后才执行 done，取锁失败时 done 为空。
func (b *batch) finish() {
	for _, d := range b.done {
		d()
	}
	b.dict = nil
}

// Select 对全部玩家标记待拉取的 key(懒加载玩家读之前必须 Select + Data,见 player.Locker)
func (this *batch) Select(keys ...any) {
	for _, p := range this.dict {
		p.Select(keys...)
	}
}

// Data 对全部玩家拉取 Select 标记的数据
func (this *batch) Data() error {
	for _, p := range this.dict {
		if err := p.Data(); err != nil {
			return err
		}
	}
	return nil
}

func (this *batch) Get(uid string) *player.Player {
	return this.dict[uid]
}

func (this *batch) Range(f func(player *player.Player) bool) {
	for _, p := range this.dict {
		if !f(p) {
			return
		}
	}
}

// Verify 校验待处理操作
func (this *batch) Verify() error {
	for _, p := range this.dict {
		if err := p.Verify(); err != nil {
			return err
		}
	}
	return nil
}

// Submit 统一提交
func (this *batch) Submit() error {
	for _, p := range this.dict {
		if cc, err := p.Updater.Submit(); err != nil {
			return err
		} else {
			p.Pending.Push(cc...)
		}
	}
	return nil
}
