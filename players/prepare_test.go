package players

import (
	"context"
	"testing"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/yyds/players/player"
)

// F9 Flusher:全部状态挂全局 Flusher 单实例;flushReset 在用例间复位
// 首次报告/占用/准备门/准备轮状态机,用例之间零残留。

// poll 轮询到终态(调用方姿势与管理 RPC 同款)
func poll(t *testing.T, maintain bool) ShutdownReport {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		r, ok := Flusher.Prepare(maintain)
		if ok {
			return r
		}
		select {
		case <-deadline:
			t.Fatal("轮询超时未达终态")
			return ShutdownReport{}
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestFlusherReady(t *testing.T) {
	flushReset(t)
	if _, ok := Flusher.Prepare(false); ok {
		t.Fatal("首次调用应仍在准备")
	}
	r := poll(t, false)
	if !r.Ready || r.Reason != "" || r.Remaining != 0 || r.ResidualQueues != 0 || r.Flush == nil {
		t.Fatalf("空管理器应即刻就绪:%+v", r)
	}
	if !Flusher.Ready() || Flusher.State() != PrepareReady {
		t.Fatalf("Ready/State 应反映终态:%d", Flusher.State())
	}
	//终态后再调用:同一份报告
	again, ok := Flusher.Prepare(false)
	if !ok || again.Flush != r.Flush {
		t.Fatalf("终态后应返回同一份报告:%+v", again)
	}
}

func TestFlusherMaintain(t *testing.T) {
	flushReset(t) //cleanup 里 phase.Maintain(false) 还原
	poll(t, true)
	if !phase.Maintain() {
		t.Fatal("maintain=true 应拉起维护门")
	}
}

func TestFlusherUnresolvedAccumulated(t *testing.T) {
	flushReset(t)
	Flusher.Unresolved = func() int64 { return 3 }
	//进程累计口径(宁严勿松):历史确定性失败→FAILED,重复调用不重新提交
	r := poll(t, false)
	if r.Ready || r.Reason != "write-failed 3" || r.Unresolved != 3 {
		t.Fatalf("累计失败应 FAILED:%+v", r)
	}
	if Flusher.Ready() || Flusher.State() != PrepareFailed {
		t.Fatalf("终态应为 Failed:%d", Flusher.State())
	}
}

func TestFlusherGateClosesTasks(t *testing.T) {
	flushReset(t)
	if _, ok := Flusher.Prepare(false); ok {
		t.Fatal("首次调用应仍在准备")
	}
	//门已关(单向):后台任务不再开新轮次
	if RunTask(context.Background(), func(context.Context) {}) {
		t.Fatal("发起后任务不应获准")
	}
	if GoTask(func(context.Context) {}) {
		t.Fatal("发起后异步任务不应获准")
	}
	poll(t, false)
	//终态后门保持关闭(单向,一轮一次)
	if RunTask(context.Background(), func(context.Context) {}) {
		t.Fatal("终态后任务仍不应获准(门单向)")
	}
}

func TestFlusherRepeatCallsOneRound(t *testing.T) {
	flushReset(t)
	//百次调用(参数混合,任何一次 true 都拉门):一轮一次,轮询收敛同一份报告
	for i := 0; i < 100; i++ {
		Flusher.Prepare(i%2 == 0)
	}
	first := poll(t, false)
	if !first.Ready {
		t.Fatalf("应就绪:%+v", first)
	}
}

// Flusher.Settle 主动清欠账:库恢复→残留清掉、玩家恢复访问;库持续不可写→
// 失败计数并保留残留(留给下一轮核对重试)。
func TestSettleResidual(t *testing.T) {
	p, b := playerWithResidual(t, false)
	if !p.Updater.HasResidual() {
		t.Fatal("构造失败:应持有残留")
	}
	//库恢复:清欠账=替玩家发起一次空请求(锁内 Reset+Release,不跑业务)
	b.err = nil
	if failed := Flusher.Settle(); failed != 0 {
		t.Fatalf("库恢复后清欠账应成功,失败 %d", failed)
	}
	if p.Updater.HasResidual() || b.calls != 2 { //构造 1 次 + 清欠账 1 次
		t.Fatalf("残留未清:calls=%d residual=%v", b.calls, p.Updater.HasResidual())
	}
	called := false
	if err := Get(p.Uid(), func(*player.Player) error { called = true; return nil }); err != nil || !called {
		t.Fatalf("清欠账后应恢复玩家访问:%v", err)
	}

	//库持续不可写:失败计数、残留保留
	p2, _ := playerWithResidual(t, false)
	if failed := Flusher.Settle(); failed < 1 || !p2.Updater.HasResidual() {
		t.Fatal("持续失败应计数并保留残留")
	}
}
