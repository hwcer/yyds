package players

import (
	"sync/atomic"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/yyds/errors"
)

// 服务器可服务性:启动阶段与维护开关均以 cosgo phase 为权威(2026-12-22 F3 收口),
// 本文件只剩 players 专属的两个薄封装与创角开关。
//
// 分工:服务窗口由 phase.Serviceable / phase.Available 回答——状态链再变(改名/增态)
// 只改 phase 两处实现,这里零改动;维护开关 phase.Maintain 由业务层置位(GM 指令、
// master 下发);创角开关仍归这里——创角是业务概念,不下沉。
//
// 维护与创角的区别:维护不满足就整服不对外服务(Serviceable),创角开关只影响新角色创建,
// 由业务层在创角接口上自行判定,框架不检查。

var (
	playersCreate atomic.Bool //是否开放创建新角色,业务层置位,默认关闭
)

// ============================================================================
// 「本进程有没有玩家容器」—— 不需要声明,manage 就是答案
// ============================================================================
//
// manage 只在 Start 里被赋值,所以 **manage == nil ⇔ 本进程从没启动过玩家系统**。
// 只提供共享数据、不持有玩家存档的微服务(社交服的公会 / 好友、世界服的跨服榜单)
// 天生如此:它们不调 Start,进程里根本没有 Players 容器 —— 那不是配置疏漏,
// 而是刻意的物理保证,「本服不碰玩家存档」靠"没有那个对象"兑现,比靠纪律可靠。
//
// 曾考虑加一个显式的 Standalone() 声明,后来删掉了:框架自己就知道答案,
// 多一个开关只是多一处要记得调、且可能与事实不符的状态。
//
// 时序上也不会误判(这是删掉声明的前提):
//
//	所有 Init() → EventTypLoaded(players.Start 挂在这里) → 所有 Start()(网关在这步才 Listen)
//
// 玩家系统起在网关开始收包之前,所以不存在"启动中 manage 还是 nil、请求已经进来"的窗口;
// 关服时 phase 迁到 Stopping/Stopped 而 manage 仍非 nil,照样被拒。

// Started 玩家系统是否已启动且未进入停止流程
//
// 生命周期跟随 cosgo phase(2026-12-22 F3 起不再自设状态位);manage 判空保留
// 「玩家容器」语义——social/world 这类进程即便进程级 Started,玩家系统也是没起过的。
// 已发起停服保存(Shutdown.Flush,状态离开 None)后为假:门关了就不再接新访问,
// 直到进程退出——Reset 只是允许再 Flush,不恢复运行态(后台脚本已经关了)。
func Started() bool {
	return manage != nil && phase.Serviceable() && Shutdown.Status() == ShutdownStatusNone
}

// Creatable 创角开关(即通常说的"是否开放注册"):不传参只查询,传参则置位后返回新值
//
// 与维护的区别:维护挡所有请求,这个只挡新角色创建,老角色照常登录玩。
// 框架本身不检查它 —— 创角是业务概念,由业务层在创角接口上自行判定;
// 这里只提供一个并发安全的开关,免得业务层各自造一套(原先走 options.Game.Values
// 那个普通 map,推送写与请求读并发访问会直接触发 Go 的并发读写 fatal)。
func Creatable(v ...bool) bool {
	if len(v) > 0 {
		playersCreate.Store(v[0])
	}
	return playersCreate.Load()
}

// Available 玩家系统能否被访问(对内),不能则返回对应错误码
//
// 公开入口 Get / Caller / Load / Login / Locker 都先过它。
//
// **不判维护**:维护的语义是"不对客户端提供服务",而 GM 接口、master 推送、调试工具
// 这些内部访问在维护期间恰恰是必须能用的 —— 维护往往就是为了做这些事。
// 维护闸门只设在客户端入口(context.handlerCaller),不要下沉到这里。
//
// 窗口判据=phase.Available()(Stopping 之前):Starting 后段放行——players.Start 在
// EventTypLoaded 就置好了 manage,后启动模块的访问照常,等 phase.Started 会卡死启动
// 序列;Stopping 起拒绝**新**访问——已在途的调用由停服保存等它自然收尾,不是这里放行。
//
// 已发起停服保存(Shutdown.Flush,状态离开 None)后同样拒绝:信号路径上 phase
// 已经拒了,这里是重复;接口在信号之前发起时,门就靠它关(批量锁等从这过)。
func Available() error {
	//没有玩家容器的进程:再往下就是 manage 的空指针崩溃。回明确错误,
	//让调用方(通常是误注册进这类服务的 Player 级路由)拿到一句能看懂的话。
	if manage == nil {
		return errors.ErrServerStandalone
	}
	if !phase.Available() {
		return errors.ErrServerClosed
	}
	if Shutdown.Status() != ShutdownStatusNone {
		return errors.ErrServerClosed
	}
	return nil
}

// Serviceable 服务器当前能否对外提供服务,不能则返回对应错误码
//
// 接入层(context.handlerCaller)在处理任何客户端请求之前调用它,一律拒绝而不是
// 让请求半推半就地进到业务里 —— 关闭过程中放进来的请求会一边加载玩家、一边被
// 保存释放掉。
//
// 已发起停服保存(Shutdown.Flush,状态离开 None)后同样拒绝:信号路径上 phase
// 已经拒了,这里是重复;接口在信号之前发起时,门就靠它关。
func Serviceable() error {
	//无玩家容器的进程也以进程阶段为准。只有访问玩家数据才需要容器。
	if !phase.Serviceable() {
		return errors.ErrServerClosed
	}
	if Shutdown.Status() != ShutdownStatusNone {
		return errors.ErrServerClosed
	}
	if phase.Maintain() {
		return errors.ErrServerMaintain
	}
	return nil
}
