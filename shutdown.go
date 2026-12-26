package yyds

import (
	"context"
	"time"

	_ "github.com/hwcer/yyds/context" // 注册默认游戏 RPC 服务
	"github.com/hwcer/yyds/players"
)

// Shutdown 与 players.Shutdown 共享同一个实例，包括玩家数据操作计数和保存报告。
//
// 运维保存失败后可 Reset 再 Flush。系统停服时由 Module.Close 返回错误，等待下次关闭重试。
// Success 后不可 Reset——后台脚本已关闭,服务器回不到运行态,只能 Close。
//
//	Flush()     拉闸+保存:状态离开 None 即关门,只处理数据不关进程
//	Occupied.Get()  查询在途玩家数据操作数
//	Progress()  排空检查:即 Status,success 即排空
//	Close()     关闭服务器:只接受 Success
//	Force()     立即以退出码 1 终止进程
//	Reset()     失败后复位,允许再 Flush
//
// 业务后台脚本(结算巡检之类)**优先用 Shutdown.Go/Ticker 或包级 SGO/Ticker**:
// Flush 开始时统一取消并等齐——不关心有多少、都是做什么的,等不齐算保存失败。
// gomcp 侧六个工具一一对应(shutdown_flush/readiness/progress/close/force/reset)。
var Shutdown = players.Shutdown

// SGO 结算脚本快捷入口,见 Shutdown.Go
func SGO(fn func(context.Context)) bool {
	return Shutdown.Go(fn)
}

// Ticker 结算轮次脚本快捷入口,见 Shutdown.Ticker
func Ticker(interval time.Duration, fn func(context.Context)) context.CancelFunc {
	return Shutdown.Ticker(interval, fn)
}
