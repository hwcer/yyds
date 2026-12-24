package gomcp

import (
	"context"
	"time"

	"github.com/hwcer/yyds"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 停服运维六接口的 MCP 面,与 yyds.Shutdown 一一对应(2026-12-24)。运维流程的编排
// (先拉网关闸、等就绪、再保存、再关)是运维侧的事,框架只提供每一步的口子:
//
//	shutdown_flush      步骤1+3  拉闸+保存(只数据不关闭)
//	shutdown_readiness  步骤2    就绪查询:请求入口在途数(Shutdown.Occupied)
//	shutdown_progress   步骤4    排空检查:保存结果
//	shutdown_close      步骤5    关闭服务器(自适应)
//	shutdown_force      步骤6    强制收尾(强退前的体面变体)
//	shutdown_reset      反悔     Flush 之后不想关服了,放闸再武装
func registerShutdown(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "shutdown_flush",
		Description: "停服保存:拉自己的闸(拒绝新请求与后台任务轮次,不是 phase 维护开关)、" +
			"等在途做完、全量落库并按间隔重试。只处理数据不关闭进程。一轮一次," +
			"重复调用返回 initiated=false。发起后只有两条路:shutdown_close 关服," +
			"或 shutdown_reset 放闸反悔;排空情况用 shutdown_progress 轮询。",
	}, shutdownFlush)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "shutdown_readiness",
		Description: "停服就绪查询:返回请求入口当前在途数(含即将被拒的请求)。归零即已就绪,可发起 shutdown_flush。",
	}, shutdownReadiness)

	mcp.AddTool(s, &mcp.Tool{
		Name: "shutdown_progress",
		Description: "停服排空检查:首轮保存(shutdown_flush)是否成功。" +
			"state=success 且 remaining/residual/unresolved 全零即排空;" +
			"否则看 reason 与 report.failed(强制收尾时即丢失名单)。state=running 表示仍在保存。",
	}, shutdownProgress)

	mcp.AddTool(s, &mcp.Tool{
		Name: "shutdown_reset",
		Description: "停服反悔:shutdown_flush 之后不想关服了,放闸再武装——客户端恢复可入、" +
			"后台任务开新轮次、已释放玩家重新登录时从库重建。前置:本轮已出结果且进程仍在服务;" +
			"停服流程已启动(shutdown_close 之后)不可反悔。",
	}, shutdownReset)

	mcp.AddTool(s, &mcp.Tool{
		Name: "shutdown_close",
		Description: "关闭服务器:进程自己走优雅停(先全量保存再退出),跳过 shutdown_flush 直接关也正确。" +
			"本工具立即回 accepted、随后进程退出——这是停服流程的终点。",
	}, shutdownClose)

	mcp.AddTool(s, &mcp.Tool{
		Name: "shutdown_force",
		Description: "强制收尾:保存不再等待,做完手上这一轮即回,丢失名单看随后 shutdown_progress 的 report.failed。" +
			"用于保存卡住时的人工决断,配合 shutdown_close 完成退出;纯 kill -9 不需要本工具。",
	}, shutdownForce)
}

type shutdownArgs struct{}

func shutdownFlush(ctx context.Context, req *mcp.CallToolRequest, args shutdownArgs) (*mcp.CallToolResult, any, error) {
	_, ok := yyds.Shutdown.Flush()
	return jsonResult(map[string]any{"initiated": ok})
}

func shutdownReadiness(ctx context.Context, req *mcp.CallToolRequest, args shutdownArgs) (*mcp.CallToolResult, any, error) {
	return jsonResult(map[string]any{"occupied": yyds.Shutdown.Occupied()})
}

func shutdownProgress(ctx context.Context, req *mcp.CallToolRequest, args shutdownArgs) (*mcp.CallToolResult, any, error) {
	return jsonResult(yyds.Shutdown.Progress())
}

func shutdownReset(ctx context.Context, req *mcp.CallToolRequest, args shutdownArgs) (*mcp.CallToolResult, any, error) {
	return jsonResult(map[string]any{"reset": yyds.Shutdown.Reset()})
}

func shutdownClose(ctx context.Context, req *mcp.CallToolRequest, args shutdownArgs) (*mcp.CallToolResult, any, error) {
	//先回包再停:Close 阻塞到进程走完全部停服序,直接调用本响应回不去
	go func() {
		time.Sleep(500 * time.Millisecond)
		yyds.Shutdown.Close()
	}()
	return jsonResult(map[string]any{"accepted": true})
}

func shutdownForce(ctx context.Context, req *mcp.CallToolRequest, args shutdownArgs) (*mcp.CallToolResult, any, error) {
	yyds.Shutdown.Force()
	return jsonResult(map[string]any{"forced": true})
}
