package gomcp

import (
	"context"

	"github.com/hwcer/yyds"
	"github.com/hwcer/yyds/players"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 停服运维六接口的 MCP 面,与 yyds.Shutdown 一一对应(2026-12-24)。运维流程的编排
// (先拉网关闸、等就绪、再保存、再关)是运维侧的事,框架只提供每一步的口子:
//
//	shutdown_flush      步骤1+3  拉闸+保存(只数据不关闭)
//	shutdown_readiness  步骤2    查询在途玩家数据操作数
//	shutdown_progress   步骤4    排空检查:状态(success 即排空)
//	shutdown_close      步骤5    关闭服务器(只接受 success)
//	shutdown_force      步骤6    强制退出(立即以退出码 1 终止进程)
//	shutdown_reset      失败复位  允许再次 flush
func registerShutdown(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "shutdown_flush",
		Description: "停服保存:状态离开 none 即关门(拒绝新请求与后台脚本,不是 phase 维护开关)、" +
			"先取消结算脚本，等待脚本退出和在途玩家数据操作归零后再遍历玩家落库。只处理数据不关闭进程。" +
			"失败按间隔重试。FlushTimeout 到期后停止派发和重试,等已开始的保存结束后判定结果。" +
			"一轮一次,重复调用 initiated=false。" +
			"成功后可 close。运维保存失败可 reset 后再 flush，系统停服失败后再次发送退出信号可重试。",
	}, shutdownFlush)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "shutdown_readiness",
		Description: "查询在途玩家数据操作数，包含排队和等锁中的操作。嵌套操作独立计数，未访问玩家数据的 RPCX 请求不计入。",
	}, shutdownReadiness)

	mcp.AddTool(s, &mcp.Tool{
		Name: "shutdown_progress",
		Description: "停服排空检查。none 为正常运行，flushing 为保存中，success 为已排空（可 close），" +
			"failed 为本轮保存失败（进入 Stopping 前可 reset 后再 flush，系统停服期间等待下一次退出信号），reset 为已复位。" +
			"report 展示本次 flush 最近一次完成的保存结果，Failed 列出未释放玩家的 UID 和原因。" +
			"尚无保存结果或已复位时不返回 report。",
	}, shutdownProgress)

	mcp.AddTool(s, &mcp.Tool{
		Name: "shutdown_reset",
		Description: "仅在保存失败（failed）且进程尚未进入 Stopping 时允许复位。" +
			"复位后可再次调用 shutdown_flush，服务器不会恢复正常运行。",
	}, shutdownReset)

	mcp.AddTool(s, &mcp.Tool{
		Name: "shutdown_close",
		Description: "仅在保存成功后异步关闭服务器。accepted 表示本次关机请求是否已受理。" +
			"模块关闭失败时进程保留在 Stopping，可再次发送退出信号重试。",
	}, shutdownClose)

	mcp.AddTool(s, &mcp.Tool{
		Name: "shutdown_force",
		Description: "立即以退出码 1 终止进程，跳过保存和模块关闭。未保存的数据和未刷盘的日志可能丢失。" +
			"进程可能在 MCP 响应送达前退出。",
	}, shutdownForce)
}

type shutdownArgs struct{}

func shutdownFlush(ctx context.Context, req *mcp.CallToolRequest, args shutdownArgs) (*mcp.CallToolResult, any, error) {
	_, ok := yyds.Shutdown.Flush()
	return jsonResult(map[string]any{"initiated": ok})
}

func shutdownReadiness(ctx context.Context, req *mcp.CallToolRequest, args shutdownArgs) (*mcp.CallToolResult, any, error) {
	return jsonResult(map[string]any{"occupied": yyds.Shutdown.Occupied.Get()})
}

func shutdownProgress(ctx context.Context, req *mcp.CallToolRequest, args shutdownArgs) (*mcp.CallToolResult, any, error) {
	r := map[string]any{"state": yyds.Shutdown.Status().String()}
	if rep := yyds.Shutdown.Report(); rep != nil {
		r["report"] = rep
	}
	return jsonResult(r)
}

func shutdownReset(ctx context.Context, req *mcp.CallToolRequest, args shutdownArgs) (*mcp.CallToolResult, any, error) {
	return jsonResult(map[string]any{"reset": yyds.Shutdown.Reset()})
}

func shutdownClose(ctx context.Context, req *mcp.CallToolRequest, args shutdownArgs) (*mcp.CallToolResult, any, error) {
	if yyds.Shutdown.Status() != players.ShutdownStatusSuccess {
		return jsonResult(map[string]any{"accepted": false,
			"reason": "数据尚未保存成功，请先用 shutdown_progress 确认进度"})
	}
	return jsonResult(map[string]any{"accepted": yyds.Shutdown.Close()})
}

func shutdownForce(ctx context.Context, req *mcp.CallToolRequest, args shutdownArgs) (*mcp.CallToolResult, any, error) {
	// 尝试回包，但 os.Exit 不会等待 HTTP 响应发送完成。
	go yyds.Shutdown.Force()
	return jsonResult(map[string]any{"forced": true})
}
