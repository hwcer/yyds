package players

import (
	"context"
	"testing"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/scc"
)

func TestTasksDuringStop(t *testing.T) {
	shutdownReset(t)
	manage = nil
	phase.Set(phase.Started)
	old := scc.Default
	scc.Default = scc.New(context.Background())
	defer func() {
		scc.Cancel()
		_ = scc.Wait(0)
		scc.Default = old
	}()
	caught := make(chan error, 1)
	scc.Default.Catch = func(err error) { caught <- err }
	entered, resume := make(chan struct{}), make(chan struct{})
	ticks := 0
	cancel := Shutdown.Ticker(time.Millisecond, func(context.Context) {
		ticks++
		if ticks == 1 {
			panic("测试单轮异常")
		}
		if ticks == 2 {
			close(entered)
			<-resume
		}
	})
	defer cancel()
	select {
	case <-entered:
	case <-time.After(time.Second):
		close(resume)
		t.Fatal("异常之后轮询没有继续")
	}
	<-caught
	phase.Set(phase.Stopping)
	no := func(context.Context) { t.Error("停服后不应发起新任务") }
	if Shutdown.Go(no) || Shutdown.occupied.Load() != 1 {
		t.Error("停止阶段应拒绝新任务并保留在途轮次")
	}
	done := launch()
	select {
	case <-done:
		close(resume)
		t.Fatal("后台任务尚未结束就完成保存")
	case <-time.After(30 * time.Millisecond):
	}
	close(resume)
	res := waitLaunch(t, done, "后台任务结束后保存应完成")
	cancel()
	scc.Cancel()
	_ = scc.Wait(0)
	if e := last(t, res.events); !res.ok || e.Report.Occupied != 0 || ticks != 2 {
		t.Fatalf("保存后占用 %d，轮次 %d", e.Report.Occupied, ticks)
	}
}
