package yyds

import (
	"time"

	"github.com/hwcer/yyds/options"
	"github.com/hwcer/yyds/players"
)

// ShutdownCheck 由宿主提供持久层计数、当前部署编号和进程启动标识，以及自检行输出函数。
// 三个回调在启动前设置。读取发生在协程退出后，只能读取本地状态，不能再发起写入。
type ShutdownCheck struct {
	Unresolved func() int64
	Identity   func() (deployment, process string)
	Warn       func(item, state string, kv ...any)
}

func (this *Module) checkShutdown() error {
	// 启动中断也会触发 EventTypStopped(Start 的 defer finish),此时没有正常停服的
	// 保存结果——flushStarted 为零即是判据(2026-12-22 F9:finish 前移到 Stopped
	// 推进之前,不再依赖 phase==Stopped 作完成判据)。
	if flushStarted.IsZero() {
		return nil
	}
	c := this.ShutdownCheck
	state := "fail"
	fields := []any{"system", "framework", "ms", time.Since(flushStarted).Milliseconds(),
		"sid", options.Game.Sid, "notify", this.notify}
	// 采样回调发生 panic 时也要输出失败，堆栈仍由事件总线记录。
	reason := "error"
	defer func() {
		if reason != "" {
			fields = append(fields, "reason", reason)
		}
		c.Warn("shutdown-step", state, fields...)
	}()
	deploy, process := c.Identity()
	identityOK := validID(deploy) && validID(process)
	if identityOK {
		fields = append(fields, "deploy", deploy, "process", process)
	}
	r, ok := players.CheckShutdown(c.Unresolved())
	if !ok {
		return nil
	}
	fields = append(fields,
		"failed", r.Unresolved, "unknown", r.ResidualQueues,
		"left", r.Remaining, "locked", r.Locked, "occupied", r.Occupied,
		"first_left", r.Flush.Remaining, "first_locked", r.Flush.Locked, "first_occupied", r.Flush.Occupied)
	state, reason = shutdownState(r, this.notify, identityOK)
	return nil
}

// 首次超时后可能补存成功。只用最终值判定，重试队列单独列为结果未定。
func shutdownState(r players.ShutdownReport, notify string, identityOK bool) (state, reason string) {
	switch {
	case r.Unresolved > 0:
		return "fail", "write-failed"
	case !identityOK || (notify != "ok" && notify != "skip") || r.Unresolved < 0:
		return "fail", "error"
	case r.ResidualQueues != 0 || r.Remaining != 0 || r.Locked != 0 || r.Occupied != 0:
		return "timeout", ""
	default:
		return "ok", ""
	}
}

// 自检行按空格分隔键值，不能让外部标识插入额外字段或换行。
func validID(id string) bool {
	for i := 0; i < len(id); i++ {
		if id[i] <= ' ' || id[i] > '~' || id[i] == '=' {
			return false
		}
	}
	return id != ""
}
