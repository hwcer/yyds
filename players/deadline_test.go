package players

import (
	"sync/atomic"
	"testing"

	"github.com/hwcer/cosgo/times"
	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/players/player"
)

// TestDeadlineKick deadlineKick:Terminate 迁移到拒绝态、EventDeadline 恰发一次、
// 重复踢幂等;顺带覆盖 Player.Deadline/SetDeadline 读写。使用 newInboxPlayer 夹具
// (带 Updater——同步监听挂在 Updater 的事件表上,裸 Player 发不出事件)。
//
// Connected 入口的到点拦截不在单测层验证:其错误(ErrLoginWaiting)与 Loading 失败
// 无法在无 DB 容器的环境下区分,归游戏服侧集成冒烟。
func TestDeadlineKick(t *testing.T) {
	fired := 0
	updater.RegisterGlobalEvent(EventDeadline, func(*updater.Updater) { fired++ })

	p := newInboxPlayer("deadline-kick")
	p.SetDeadline(times.Now().Unix() - 1) //已过期
	if d := p.Deadline(); d <= 0 {
		t.Fatalf("SetDeadline 后应读到过期时刻,实得 %d", d)
	}

	deadlineKick(p)
	if fired != 1 {
		t.Fatalf("EventDeadline 应恰发一次,实得 %d", fired)
	}
	if s := atomic.LoadInt32(&p.Status); s != player.StatusTerminated {
		t.Fatalf("踢线后应为 Terminated,实得 %v", s)
	}

	deadlineKick(p) //拒绝态下幂等,不再发事件
	if fired != 1 {
		t.Fatalf("拒绝态重复踢不应再发事件,实得 %d", fired)
	}

	p.SetDeadline(0)
	if d := p.Deadline(); d != 0 {
		t.Fatalf("SetDeadline(0) 应清除限制,实得 %d", d)
	}
}
