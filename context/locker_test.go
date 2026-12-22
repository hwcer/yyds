package context

import (
	"errors"
	"testing"

	"github.com/hwcer/updater"
	yerrors "github.com/hwcer/yyds/errors"
	"github.com/hwcer/yyds/players/player"
)

// 未启动玩家容器时，跨玩家调用会提前返回。外层仍应拿回锁并看到重置错误。
func TestLockBackResetFailure(t *testing.T) {
	for _, method := range []string{"GetPlayer", "Mutex"} {
		t.Run(method, func(t *testing.T) {
			p := player.New("self", false)
			p.Updater = updater.New().New(p)
			p.Lock()
			defer p.Unlock()
			defer p.Release()
			if err := p.Reset(); err != nil {
				t.Fatal(err)
			}
			rejected := errors.New("重置失败")
			p.Updater.On(updater.EventTypeReset, func(u *updater.Updater) bool {
				u.Error = rejected
				return false
			})
			c := &Context{Player: p}
			called := false
			handle := func(*player.Player) error { called = true; return nil }
			var err error
			if method == "GetPlayer" {
				err = c.GetPlayer("other", handle)
			} else {
				_, err = c.Mutex().Lock([]string{"other"}, nil, nil, func() { called = true })
			}
			if c.Player != p || !errors.Is(err, rejected) || !errors.Is(err, yerrors.ErrServerStandalone) {
				t.Fatalf("锁回时应恢复玩家并保留两处错误，实得 %v", err)
			}
			if err := c.GetPlayer(p.Uid(), handle); err != rejected || called {
				t.Fatal("重置失败后不能再执行自身回调")
			}
		})
	}
}
