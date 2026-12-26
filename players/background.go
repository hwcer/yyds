package players

import (
	"fmt"
	"runtime/debug"
	"sync/atomic"

	"github.com/hwcer/cosgo/registry"
	"github.com/hwcer/logger"
	"github.com/hwcer/yyds/players/player"
)

// Background 为指定玩家收集工作，提交时按 UID 加载和锁定玩家。
// 由同一调用方顺序使用，收集期间不持有玩家对象或玩家锁。
func Background(uid string, works ...player.Handle) *background {
	b := &background{uid: uid}
	b.Handle(works...)
	return b
}

type background struct {
	uid   string
	works []player.Handle

	// 心跳、回收和停服保存绑定扫描到的实例，不按 UID 重新加载。
	p        *player.Player
	check    func(*background) error // 持锁后、Reset 前复查本次工作和收尾动作
	finish   player.Handle           // Release 后、解锁前执行
	stopping bool                    // 停服保存允许在关门后执行
}

func backgroundWithPlayer(p *player.Player, works ...player.Handle) *background {
	return &background{p: p, uid: p.Uid(), works: works}
}

// Handle 按传入顺序追加回调，可同步提交或异步投递。
func (b *background) Handle(works ...player.Handle) {
	b.works = append(b.works, works...)
}

// Submit 同步执行当前批次，调用方不能已持有该玩家锁。
// 空批次直接返回。执行失败也不重放已取出的回调。
func (b *background) Submit() error {
	if len(b.works) == 0 {
		return nil
	}
	// 先取走当前批次，回调中追加的工作留给下一次 Submit。
	batch := *b
	b.works = nil
	if batch.p == nil {
		if err := backgrounds.begin(batch.uid); err != nil {
			return err
		}
		defer backgrounds.end(batch.uid)
	}
	return batch.execute()
}

// Async 非阻塞投递当前批次。返回 false 时回调留在原批次，可再次提交。
// 成功只表示已接收，异步执行错误记入日志。
func (b *background) Async() bool {
	if len(b.works) == 0 {
		return false
	}
	batch := *b
	b.works = nil
	if !backgrounds.post(&batch) {
		b.works = batch.works
		return false
	}
	return true
}

// execute 在批次副本上复查，取消收尾时不修改扫描协程仍在读取的登记信息。
func (b background) execute() (err error) {
	p := b.p
	if p != nil {
		p.Lock()
		defer p.Unlock()
	}
	// 复查通过后才算进入释放流程。先将 panic 转为错误，再在解锁前统计失败。
	releasing := false
	defer func() {
		if e := recover(); e != nil {
			err = fmt.Errorf("panic: %v", e)
			logger.Error("Players.background uid:%v %v\n%s", b.uid, err, debug.Stack())
		}
		if releasing && err != nil && err != errTaskExpired {
			p.ReleaseTimes.Add(1)
		}
	}()
	if p == nil {
		// 入队前已准入，停服等待这些业务完成后才取玩家快照。
		return loadAdmitted(b.uid, false, false, b.run)
	}

	// 等锁期间可能已开始停服，后台任务把保存交给 Flush。
	if !b.stopping && !Shutdown.Healthy() {
		return errTaskExpired
	}
	if b.check != nil {
		if err := b.check(&b); err != nil {
			return err
		}
	}
	releasing = b.finish != nil
	if p.Updater != nil {
		if err := withRequest(p, b.run); err != nil {
			return err
		}
	}
	if releasing {
		// 提交或 Release 期间到达的业务仍可使用原实例。
		if !b.stopping && atomic.LoadInt32(&p.Status) != player.StatusTerminated && backgrounds.busy(p.Key()) {
			return errTaskExpired
		}
		return b.finish(p)
	}
	return nil
}

func (b *background) run(p *player.Player) error {
	if b.p == nil {
		// 只延长离线缓存寿命，不能让后台业务代替客户端保活。
		defer func() {
			switch atomic.LoadInt32(&p.Status) {
			case player.StatusNone, player.StatusOffline:
				p.KeepAlive(0)
			}
		}()
	}
	for i, handle := range b.works {
		err := handle(p)
		if err == nil {
			err = p.Error
		}
		if err != nil {
			// Release 会清除请求错误，停服重试也会覆盖上一轮报告。
			logger.Error("玩家后台业务失败 uid=%s status=%s callback=%s step=%d/%d err=%v",
				p.Uid(), player.StatusName(atomic.LoadInt32(&p.Status)), registry.FuncName(handle), i+1, len(b.works), err)
			return err
		}
	}
	ops, err := p.Submit()
	for _, op := range ops {
		op.Release()
	}
	return err
}
