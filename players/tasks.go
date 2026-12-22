package players

import (
	"context"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/scc"
)

// beginTask 在判断阶段前登记，保证已通过的任务不会落在 Flush 快照之后。
// 准备门(F9):Flusher.state 离开 Idle 即关门(Prepare 发起),后台任务不再
// 开新轮次——已在途的当轮照常完成。
func beginTask() bool {
	Flusher.occupied.Add(1)
	if Flusher.state.Load() != PrepareIdle || !phase.Available() {
		Flusher.occupied.Add(-1)
		return false
	}
	return true
}

// RunTask 同步执行一轮后台工作。返回值只表示是否获准开始，panic 由 scc 上报。
func RunTask(ctx context.Context, f func(context.Context)) bool {
	if !beginTask() {
		return false
	}
	defer Flusher.occupied.Add(-1)
	scc.Try(ctx, f)
	return true
}

// GoTask 在启动协程前登记，覆盖投递到实际开始执行之间的间隔。
func GoTask(f func(context.Context)) bool {
	if !beginTask() {
		return false
	}
	scc.SGO(func(ctx context.Context) {
		defer Flusher.occupied.Add(-1)
		f(ctx)
	})
	return true
}

// TaskTicker 每轮单独登记。等待下一轮的时间不占用 Flush，取消方式同 scc.Ticker。
func TaskTicker(interval time.Duration, f func(context.Context)) context.CancelFunc {
	return scc.Ticker(interval, func(ctx context.Context) {
		if !beginTask() {
			return
		}
		defer Flusher.occupied.Add(-1)
		f(ctx)
	})
}
