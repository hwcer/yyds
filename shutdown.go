package yyds

import (
	"github.com/hwcer/yyds/context"
	"github.com/hwcer/yyds/players"
)

// Shutdown 停服运维统一收口(2026-12-24):本体是 players.Shutdown 的指针别名
// (实现留在 players——深度耦合玩家容器、执行池与释放链;🔴必须指针,值拷贝会让
// atomics 各持一份,闸门分家),就绪查询的计数在 context(handlerCaller 是唯一
// 挂点)——root 同时看得见两边,接线在此完成,运维只看 yyds.Shutdown 这一处。
//
//	Flush()     拉闸+保存:自己的闸(closing,非 phase 维护),只处理数据不关进程
//	Occupied()  就绪查询:请求入口在途数,归零即就绪
//	Progress()  排空检查:首轮保存是否成功
//	Close()     关闭服务器:自适应,跳过 Flush 直接 Close 也正确
//	Force()     强制收尾:强退前的体面变体,带丢失名单
//	Reset()     反悔:Flush 之后不想关服了,放闸再武装
//
// gomcp 侧六个工具一一对应(shutdown_flush/readiness/progress/close/force/reset)。
var Shutdown = players.Shutdown

func init() {
	//Occupied 接线:players 不能反向 import context(环),计数读口以 func 字段
	//注入(与 Unresolved 同款),由本包收口——players 侧 init 默认恒 0(没有请求
	//入口的进程本就没有在途请求)
	players.Shutdown.Occupied = context.Occupied
}
