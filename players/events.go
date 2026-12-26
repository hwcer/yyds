package players

import (
	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/players/inbox"
	"github.com/hwcer/yyds/players/player"
)

// player Event 管理的是用户生命周期
// updater Event 管理的是请求生命周期

const (
	EventConnect updater.EventType = -iota - 100
	EventReplace
	EventReconnect
	EventDisconnect
	EventOffline
	EventDeadline //会话截止到点(实名防沉迷),daemon 踢线时发出;业务侧在此落"下次可登录时间"一类的档案
)

// -100 段为框架保留（上面的玩家生命周期）；业务自定义系统事件在自定义段
//（如 -200）自行定义常量，机制（Emit/On/inbox.On）对任意 EventType 开放。

// 全局系统事件,
// 业务事件只走player不能走这里

// On 注册同步系统事件监听：随 Emit 立即执行（域级注册，永不取消）。
// 发射点可能持锁在请求路径上（Connect 等），监听只做轻量/只读工作；
// 重活与失败重试走 Async。
func On(t updater.EventType, handle updater.EventFunc) {
	updater.RegisterGlobalEvent(t, handle)
}

// Emit 在玩家锁内触发系统事件。同步监听立即执行，异步事件和载荷进入玩家收件箱，
// 由 daemon 在后续心跳投递给执行池。
func Emit(p *player.Player, t updater.EventType, args ...int64) {
	if p.Updater == nil {
		return
	}
	p.Updater.Emit(t)
	p.Inbox.Emit(t, args)
}

// Inbox 注册异步（收件箱）系统事件监听，等同 inbox.On——事件注册入口统一在本包
// （On 同步 / Inbox 异步），实现于 players/inbox 子包。
func Inbox(t updater.EventType, handle inbox.Func) {
	inbox.On(t, handle)
}
