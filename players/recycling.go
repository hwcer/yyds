package players

import (
	"cmp"
	"errors"
	"runtime/debug"
	"slices"
	"sync/atomic"

	"github.com/hwcer/cosgo/times"
	"github.com/hwcer/logger"
	"github.com/hwcer/yyds/players/player"
)

// Recycling 由 daemon 单协程扫描玩家，按额度和游标生成后台任务。
var Recycling = recycling{}

type recycling struct {
	first, retry recycleCursor
	retryNext    bool
}

var errTaskExpired = errors.New("迁移条件已失效")

// ErrNotReleasable 玩家当前的状态不允许释放(加载中等,等状态迁移);包装后带状态名
var ErrNotReleasable = errors.New("状态不允许释放")

// ErrInboxPending 本轮又产生了事件且未达到释放上限，保留玩家等待下一轮。
var ErrInboxPending = errors.New("收件箱仍有待处理事件")

func (r *recycling) scan() {
	if !Shutdown.Healthy() {
		return
	}
	defer func() {
		if e := recover(); e != nil {
			logger.Debug("Players.recycling scan error:%v \n %v", e, string(debug.Stack()))
		}
	}()
	now := times.Now().Unix()
	var total, reserved int32
	var first, retry []recycleCandidate
	var urgent []*background
	work := make(scanTasks)
	manage.Range(func(key string, p *player.Player) bool {
		total++
		// 先查登记，再读状态。执行池可能刚卸载快照中的玩家并撤销登记。
		queued, pending := backgrounds.pending.Load(p)
		status := atomic.LoadInt32(&p.Status)
		retrying := status == player.StatusOffline && p.ReleaseTimes.Load() > 0
		// 每个玩家最多预留一个名额。重试玩家即使本轮只执行普通工作，也保留名额。
		if retrying || status == player.StatusTerminated || status == player.StatusReleased ||
			(pending && queued.(*background).finish != nil) {
			reserved++
		}
		if pending || status == player.StatusReleased {
			return true
		}

		// 状态迁移和被踢玩家优先投递，不占用常规回收批次。
		due := heartbeatAction(p, status, now) != nil
		terminated := status == player.StatusTerminated
		if handles := scanHandles(p, due, terminated); len(handles) != 0 {
			task := backgroundWithPlayer(p, handles...)
			if terminated {
				task.finish = released
			}
			if due || terminated {
				urgent = append(urgent, task)
				return true
			}
			work[p] = task
		}

		// 业务占用只影响回收资格，不影响已收集的工作。
		if (status == player.StatusOffline || status == player.StatusNone) && !backgrounds.busy(key) {
			at := p.Heartbeat()
			item := recycleCandidate{recycleCursor{at, key}, p}
			if retrying {
				retry = append(retry, item)
			} else if at < now-Options.OfflineTime {
				first = append(first, item)
			}
		}
		return true
	})
	playersMemory.Store(total)

	// 先处理到期、掉线、离线和被踢玩家，再按额度组合回收，最后投递其余工作。
	for _, task := range urgent {
		if !task.postScan() {
			return
		}
	}
	if !r.schedule(total, reserved, first, retry, work) {
		return
	}
	for _, task := range work {
		if !task.postScan() {
			return
		}
	}
}

// scanHandles 同时用于扫描和持锁复查。状态迁移、Reset 也可能在本轮产生信箱事件。
func scanHandles(p *player.Player, due, releasing bool) []player.Handle {
	var works []player.Handle
	if due {
		works = append(works, heartbeat)
	}
	if len(works) > 0 || releasing || p.Inbox.Pending() {
		works = append(works, flushInbox)
	}
	return works
}

func (b *background) postScan() bool {
	b.check = checkScan
	return b.Async()
}

// scanTasks 保存本轮尚未投递的普通工作。选中回收时取走原任务，附加卸载。
type scanTasks map[*player.Player]*background

func (work scanTasks) release(p *player.Player) bool {
	task := work[p]
	if task == nil {
		task = backgroundWithPlayer(p, scanHandles(p, false, true)...)
	} else {
		delete(work, p)
	}
	task.finish = released
	return task.postScan()
}

type recycleCursor struct {
	heartbeat int64
	key       string
}

type recycleCandidate struct {
	pos recycleCursor
	p   *player.Player
}

func (a recycleCursor) compare(b recycleCursor) int {
	return cmp.Or(cmp.Compare(a.heartbeat, b.heartbeat), cmp.Compare(a.key, b.key))
}

// 以扫描时的心跳快照排序。同秒按玩家键区分，上次玩家已移除也能找到后继。
func (c recycleCursor) start(list []recycleCandidate) int {
	slices.SortFunc(list, func(a, b recycleCandidate) int { return a.pos.compare(b.pos) })
	i, found := slices.BinarySearchFunc(list, c, func(a recycleCandidate, b recycleCursor) int {
		return a.pos.compare(b)
	})
	if found {
		i++
	}
	return i
}

// 首次回收受缓存阈值限制，失败重试每轮都有资格。两组交替投递，任一组用完后
// 另一组可补足批次。成功投递后才推进游标。
func (r *recycling) schedule(total, reserved int32, first, retry []recycleCandidate, work scanTasks) bool {
	firstLeft := 0
	if total >= Options.MemoryPlayer+Options.MemoryRelease {
		// 已安排的回收和待重试玩家都可能释放，首次回收只补足剩余差额。
		excess := int(total - Options.MemoryPlayer - reserved)
		firstLeft = min(len(first), max(0, excess))
	}
	var i int
	if firstLeft > 0 {
		i = r.first.start(first)
	}
	j, retryLeft := r.retry.start(retry), len(retry)
	for range Options.ReleaseBatch {
		if firstLeft == 0 && retryLeft == 0 {
			return true
		}
		if retryLeft > 0 && (r.retryNext || firstLeft == 0) {
			item := retry[j%len(retry)]
			if !work.release(item.p) {
				return false
			}
			r.retry, r.retryNext = item.pos, false
			j++
			retryLeft--
		} else {
			item := first[i%len(first)]
			if !work.release(item.p) {
				return false
			}
			r.first, r.retryNext = item.pos, true
			i++
			firstLeft--
		}
	}
	if firstLeft+retryLeft > 0 {
		logger.Trace("Players.release 本批已投递 %d 个，剩余首次回收 %d 个，重试 %d 个", Options.ReleaseBatch, firstLeft, retryLeft)
	}
	return true
}
