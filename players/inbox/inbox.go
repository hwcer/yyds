// Package inbox 提供玩家系统事件的收件箱。由玩家心跳或释放流程在锁内调用 Flush。
//
// # 执行时机
//
// players.Emit 发射系统事件时：同步监听（players.On 注册）立即执行（u.Emit）；
// 有异步监听（本包 On 注册）的事件直接进入 Player.Inbox。daemon 每 tick
// 扫描有待处理事件的玩家，经状态迁移执行池派发
// （玩家锁内由调用方统一 Reset、执行状态迁移、Flush、Submit 和 Release）。
//
// 监听器里再次投递的事件留到下一次处理。后台任务等待玩家锁，执行池队列满时由下次扫描重试。
// 玩家成功卸载后清空待处理事件和监听冷却时间。
//
// # CD 门闸（Func 返回值语义：按监听隔离、闸住丢弃、新事件触发）
//
// 门闸的归属是**事件 × 监听 × 玩家**：同一事件的不同监听各管各的 CD，互不干扰——
// A 要 60s、B 要 3600s 时各自按各自节奏触发，无 CD 的监听（返回 0）永不被别人的
// 门闸挡住。返回 0 = 无 CD，每次都执行；返回 T>0 = **本监听**下次允许执行的绝对
// 时刻（unix 秒，基准 u.Unix()）。
//
// 闸住的监听对当条事件就是**丢弃**（不缓存不补跑），CD 结束后再收到事件才会触发。
// CD 是频率控制不是重试队列——消费方要「到期后再试」的，靠事件源再次发射（如登录
// 事件下次登录必发）。同批同事件多条：首条执行设新门闸后，后续条目对该监听同样
// 丢弃。时刻基准 u.Unix()（调用方 Reset 时刷新）。
//
// # 玩家收件箱
//
// Inbox 是 Player 的固定字段，直接保存待处理事件和监听冷却时间。
// daemon 只通过 Pending 无锁读取标记，其余操作均在玩家锁内执行。handler 后台执行没有
// 请求上下文：不推 S2CUpdate，改动由尾随 Submit 统一落库，客户端靠下次登录/拉取
// 看见。事件可能重复（登录链路跨天重跑等），handler 必须幂等。
//
// # 事件 id 归业务层
//
// 机制对任意 updater.EventType 开放：框架只保留 -100 段（players/events.go 的玩家
// 生命周期），业务自定义系统事件在自定义段（如 -200）自行定义常量。
package inbox

import (
	"sync/atomic"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/logger"
	"github.com/hwcer/updater"
)

// Func 异步系统事件监听。返回 0 = 无 CD；返回 T>0 = **本监听**下次允许执行的
// 绝对时刻（unix 秒，基准 u.Unix()）。门闸按事件×监听×玩家隔离,同事件多个监听
// 各管各的 CD,互不干扰。闸住丢弃、新事件触发,语义见包注释。
type Func func(u *updater.Updater, vs ...int64) int64

// listener 注册期包装:idx 是事件内稳定下标(handles 启动期封板后只读),
// 作为门闸 nexts 的 key 组成部分。
type listener struct {
	fn  Func
	idx int32
}

// handles 异步监听注册表：仅启动期写入（On），运行期只读 ⇒ 无锁。
var handles = map[updater.EventType][]listener{}

// On 注册异步系统事件监听：发射时只缓存不执行，由 players daemon 心跳经执行池
// 进玩家协程执行。仅启动期调用（运行期注册与派发竞争，phase 封板后拒绝）；
// 与同步监听 players.On 可并存于同一事件。
func On(t updater.EventType, handle Func) {
	if phase.Sealed() {
		phase.Alert("players/inbox.On(%v)", t)
		return
	}
	handles[t] = append(handles[t], listener{fn: handle, idx: int32(len(handles[t]))})
}

// event 待处理记录的最小载荷。
type event struct {
	t  updater.EventType
	vs []int64
}

// Key 门闸键：事件 × 监听下标。同事件各监听各管各的 CD。
type Key struct {
	t   updater.EventType
	idx int32
}

// Inbox 随玩家对象存活，首次使用后不可复制或整体赋值。
type Inbox struct {
	u      *updater.Updater
	events []event
	nexts  map[Key]int64 // 各监听下次允许执行的时刻，首次设置冷却时间时分配
	flag   atomic.Bool
}

// Init 在玩家加载时设置当前 Updater。
func (a *Inbox) Init(u *updater.Updater) {
	a.u = u
}

// Clear 在玩家成功卸载后释放 Updater 引用、待处理事件和监听冷却时间。
func (a *Inbox) Clear() {
	a.u = nil
	a.events = nil
	a.nexts = nil
	a.flag.Store(false)
}

// Pending 仅查询原子标记，可在玩家锁外调用。
func (a *Inbox) Pending() bool {
	return a.flag.Load()
}

// Emit 在玩家锁内投递事件。各监听的冷却时间在派发时检查。
func (a *Inbox) Emit(t updater.EventType, args []int64) {
	if len(handles[t]) == 0 {
		return
	}
	a.events = append(a.events, event{t: t, vs: append([]int64(nil), args...)})
	a.flag.Store(true)
}

// Flush 在玩家锁内派发一批事件。调用方负责请求周期和提交，嵌套投递留到下一轮。
func (a *Inbox) Flush() {
	if !a.Pending() || a.u == nil {
		return
	}
	var uid string
	if e := a.u.Entity(); e != nil {
		uid = e.Id()
	}
	events := a.events
	a.events = nil
	a.flag.Store(false)
	for _, ev := range events {
		for _, l := range handles[ev.t] {
			g := Key{t: ev.t, idx: l.idx}
			if a.u.Unix() < a.nexts[g] {
				continue //本监听闸内:丢弃该条,CD 结束后靠新事件再触发
			}
			if at := a.invoke(l.fn, uid, g, ev.vs); at > a.nexts[g] {
				if a.nexts == nil {
					a.nexts = make(map[Key]int64)
				}
				a.nexts[g] = at
			}
		}
	}
}

// invoke 独立 recover 执行单个监听；panic 按「无 CD」处理（不闸死误伤后续重试）。
func (a *Inbox) invoke(h Func, uid string, key Key, vs []int64) (next int64) {
	hadError := a.u.Error != nil
	defer func() {
		if e := recover(); e != nil {
			logger.Error("玩家信箱监听 panic uid=%s event=%d listener=%d err=%v", uid, key.t, key.idx, e)
			next = 0
		} else if !hadError && a.u.Error != nil {
			// 只记录首次设置错误的监听器，避免把已有错误归到后续监听器。
			logger.Warn("玩家信箱监听失败 uid=%s event=%d listener=%d err=%v", uid, key.t, key.idx, a.u.Error)
		}
	}()
	return h(a.u, vs...)
}
