package players

import (
	"time"

	"github.com/hwcer/cosmo"
)

const defaultReleaseLimit = 3

// Options 玩家系统的运行时配置,**必须在 players.Start 之前设定**。
//
// 📌 并发模型只有一种:每玩家一把互斥锁(Player.Lock/Unlock),业务跑在调用方(rpcx 请求)协程上。
// 曾经还有一个 AsyncModelActor(每玩家一条通道、业务在通道里执行),已整体移除 ——
// 原因与"什么时候值得重做"见 players/README.md 的「为什么没有 actor 模式」,加回来之前先读那一节。
var Options = struct {
	//Preload 启动时预加载哪些玩家。不配则不预加载(启动日志里会 Alert 一句)
	Preload Preload

	// MemoryPlayer 常驻玩家目标数量。低于触发阈值时仍会重试此前未完成的释放。
	MemoryPlayer int32

	//MemoryRelease 首次回收的触发余量。缓存总量达到 MemoryPlayer + MemoryRelease 后开始首次回收。
	//留这段余量是为了避免在阈值上反复横跳(刚放掉一个又立刻越线)
	MemoryRelease int32

	// ReleaseBatch 每轮首次回收和失败重试共享的投递上限。被踢玩家单独处理。
	// 两组交替使用名额，一组用完后另一组可补足。非正值由 Start 设为 100。
	ReleaseBatch int32

	// ReleaseLimit 此前释放失败次数加上本轮达到该值时，新事件不再推迟释放。
	// 后台回收和停服保存共用，非正值默认 3。达到上限仍须成功提交和卸载。
	ReleaseLimit int

	//Heartbeat ⚠ 是 **daemon 的扫描间隔**(秒),不是客户端心跳间隔(那个由网关决定),
	//也与 Player.Heartbeat()(最后一次心跳的时间戳)不是一回事。
	//下面三档超时的判定精度就是它 —— 调大等于状态迁移整体变迟钝。
	Heartbeat int64

	//ConnectedTime 在线玩家 N 秒无心跳 → 视为假死,迁 Disconnect,触发 EventDisconnect
	ConnectedTime int64
	//DisconnectTime 断开连接 N 秒 → 迁 Offline,触发 EventOffline
	DisconnectTime int64
	// OfflineTime 离线多久后可以首次回收，单位为秒。
	OfflineTime int64

	// MigrateWorker 后台异步执行池和停服保存池各自的并发度，非正值默认 4。
	// 异步业务、心跳和回收共用后台池。停服保存独立调度，按数据库能承受的写入并发配置。
	MigrateWorker int

	//FlushTimeout 每次 Shutdown.Flush 的调度预算，含脚本和请求收尾、首次保存及全部重试。
	//超时后停止派发和重试，等待已开始的保存结束。全部释放即成功，否则失败。
	//等待玩家锁和数据库写入可能使实际耗时超过预算。非正值默认 30 秒。
	FlushTimeout time.Duration

	//FlushRetryInterval 保存失败后再次尝试释放剩余玩家的间隔。非正值默认 5 秒。
	FlushRetryInterval time.Duration
}{
	MemoryPlayer:  2000,
	MemoryRelease: 100,
	ReleaseBatch:  100,
	ReleaseLimit:  defaultReleaseLimit,

	Heartbeat:      5,   //daemon 扫描间隔
	ConnectedTime:  120, //无心跳多久算假死
	DisconnectTime: 120, //断线多久算掉线
	OfflineTime:    60,  //首次回收前的离线时间

	MigrateWorker: 4,
	FlushTimeout:  time.Second * 30,

	FlushRetryInterval: time.Second * 5,
}

// Preload 预加载数据源。不实现则跳过预加载,玩家全部按需加载
type Preload interface {
	TX() *cosmo.DB //返回当前数据库操作，设定好排序以及过滤条件
	Limit() int64  // 最大加载玩家数量
}
