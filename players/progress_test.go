package players

import (
	"context"
	"testing"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/yyds/errors"
)

// 六接口之 Reset/Progress:放闸再武装、终态镜像、守卫与状态迁移。

// waitRoundDone 等本轮保存结束(测试侧的排空等待)
func waitRoundDone(t *testing.T, d time.Duration) {
	t.Helper()
	rd := Shutdown.current.Load()
	if rd == nil {
		t.Fatal("应有本轮通道对")
	}
	select {
	case <-rd.done:
	case <-time.After(d):
		t.Fatal("等待本轮保存结束超时")
	}
}

// TestResetRearms Flush 之后反悔:放闸、门重开、Progress 回 none;再 Flush 是新一轮
// (通道对新造、报告新出),两轮互不污染。
func TestResetRearms(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)

	if _, ok := flush(); !ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	waitRoundDone(t, 3*time.Second)
	first := Shutdown.report.Load()
	if first == nil {
		t.Fatal("首轮应有报告")
	}
	if p := Shutdown.Progress(); p.State != "success" {
		t.Fatalf("空管理器应即刻成功:%+v", p)
	}
	if err := Serviceable(); err != errors.ErrServerClosed {
		t.Fatalf("关门后 Serviceable 应拒,实得 %v", err)
	}

	if !Shutdown.Reset() {
		t.Fatal("本轮已结束且仍在服务,应可反悔")
	}
	if Shutdown.closing.Load() {
		t.Fatal("放闸后 closing 应复位")
	}
	if p := Shutdown.Progress(); p.State != "none" {
		t.Fatalf("再武装后 Progress 应回 none:%+v", p)
	}
	if err := Serviceable(); err != nil {
		t.Fatalf("放闸后应恢复服务,实得 %v", err)
	}
	if !Started() {
		t.Fatal("放闸后玩家系统应恢复已启动")
	}
	if !Shutdown.Go(func(context.Context) {}) {
		t.Fatal("放闸后后台任务应重新获准")
	}

	//再 Flush 是新一轮:通道对新造,报告重新出
	old := Shutdown.current.Load()
	events, ok := flush()
	if !ok {
		t.Fatal("再武装后应能再次发起")
	}
	if rd := Shutdown.current.Load(); rd == old {
		t.Fatal("新一轮应有新的通道对")
	}
	e := last(t, events)
	if e.State != RetrySuccess {
		t.Fatalf("新一轮应正常收场:%+v", e)
	}
	if Shutdown.report.Load() == first || Shutdown.report.Load() == nil {
		t.Fatal("新一轮应有自己的报告")
	}
}

// TestResetGuards 未发起过、保存进行中、停服流程中:一律拒绝,幂等可重试。
func TestResetGuards(t *testing.T) {
	shutdownReset(t)
	phase.Set(phase.Started)

	//未发起过
	if Shutdown.Reset() {
		t.Fatal("还没 Flush 过不应可反悔")
	}
	//占住闸但不起保存(保存进行中:无报告)
	if !Shutdown.closing.CompareAndSwap(false, true) {
		t.Fatal("测试前置:占住关门标志失败")
	}
	Shutdown.current.Store(&round{done: make(chan struct{}), progress: make(chan RetryEvent, progressCap)})
	if Shutdown.Reset() {
		t.Fatal("本轮仍在保存(无报告)不应可反悔")
	}
	//停服流程中:有报告也不放闸
	Shutdown.report.Store(&FlushReport{})
	phase.Set(phase.Stopping)
	if Shutdown.Reset() {
		t.Fatal("Stopping 中不应可反悔")
	}
}

// TestProgressStates none→running→success 的迁移与字段口径。
func TestProgressStates(t *testing.T) {
	shutdownReset(t)
	if p := Shutdown.Progress(); p.State != "none" {
		t.Fatalf("未发起应为 none:%+v", p)
	}
	//running:占住闸,不起保存;Remaining 报在途占用
	Shutdown.closing.Store(true)
	Shutdown.current.Store(&round{done: make(chan struct{}), progress: make(chan RetryEvent, progressCap)})
	Shutdown.occupied.Store(2)
	if p := Shutdown.Progress(); p.State != "running" || p.Remaining != 2 {
		t.Fatalf("进行中应为 running 且带在途占用:%+v", p)
	}
	Shutdown.occupied.Store(0)
	Shutdown.current.Store(nil)
	Shutdown.closing.Store(false)

	//success:真实一轮
	phase.Set(phase.Started)
	if _, ok := flush(); !ok {
		t.Fatal("首个调用者应拿到关服权限")
	}
	waitRoundDone(t, 3*time.Second)
	p := Shutdown.Progress()
	if p.State != "success" || p.Remaining != 0 || p.Residual != 0 || p.Report == nil {
		t.Fatalf("空管理器一轮应 success 且现场全零:%+v", p)
	}
}
