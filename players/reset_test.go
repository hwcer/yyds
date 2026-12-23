package players

import (
	"errors"
	"testing"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/updater"
	"github.com/hwcer/yyds/players/player"
)

type resetBulk struct {
	nopBulk
	err   error
	calls int
}

func (b *resetBulk) Submit() error {
	b.calls++
	return b.err
}

func playerWithResidual(t *testing.T, lazy bool) (*player.Player, *resetBulk) {
	t.Helper()
	shutdownReset(t)
	phase.Set(phase.Started)
	b := &resetBulk{err: errors.New("批写失败")}
	m := updater.New()
	m.Config.BulkWrite = func(*updater.Updater) updater.BulkWrite { return b }
	p := player.New(testUid(91), false)
	p.Updater = m.New(p)
	if _, err := p.Updater.Loading(lazy); err != nil {
		t.Fatal(err)
	}
	if err := p.Reset(); err != nil {
		t.Fatal(err)
	}
	p.BulkWrite()
	if _, err := p.Submit(); err != b.err {
		t.Fatalf("构造残留失败 %v", err)
	}
	p.Release()
	manage.Store(p.Key(), p)
	//用例结束把残留清掉:残留队列数是进程级计数,不清会漏给后面的用例
	//(Prepare 的 READY 条件里有它)
	t.Cleanup(func() {
		b.err = nil
		p.Lock()
		p.Reset()
		p.Release()
		p.Unlock()
	})
	return p, b
}

func TestResetRejectsPlayerAccess(t *testing.T) {
	p, b := playerWithResidual(t, false)
	uid := p.Uid()
	called := 0
	handle := func(*player.Player) error { called++; return nil }
	other := testUid(92)
	check := func(name string, err error, attempts int) {
		t.Helper()
		if err != b.err || called != 0 || b.calls != attempts || p.Error != nil || Shutdown.occupied.Load() != 0 {
			t.Fatalf("%s 错误 %v，回调 %d 次，提交 %d 次，残留错误 %v，占用 %d", name, err, called, b.calls, p.Error, Shutdown.occupied.Load())
		}
	}
	check("Get", Get(uid, handle), 2)
	check("Load", Load(uid, false, handle), 3)
	check("Login", Login(uid, false, nil, handle), 4)
	_, err := Locker([]string{other, uid}, nil, func(player.Locker, any) (any, error) {
		called++
		return nil, nil
	}, func() { called++ })
	check("Locker", err, 5)
	b.err = nil
	_, err = Locker([]string{other, uid}, nil, func(l player.Locker, _ any) (any, error) {
		return nil, handle(l.Get(uid))
	}, func() { called++ })
	if err != nil || called != 2 || b.calls != 6 {
		t.Fatalf("恢复后批量访问失败 %v，回调 %d 次，提交 %d 次", err, called, b.calls)
	}
}

func TestResetBlocksLazyPromotion(t *testing.T) {
	p, b := playerWithResidual(t, true)
	called := false
	handle := func(*player.Player) error { called = true; return nil }
	if err := Load(p.Uid(), false, handle); err != b.err || called || p.Loaded() || b.calls != 2 {
		t.Fatalf("残留未清时不应转全量，错误 %v，提交 %d 次", err, b.calls)
	}
	b.err = nil
	if err := Load(p.Uid(), false, handle); err != nil || !called || !p.Loaded() || b.calls != 3 {
		t.Fatalf("恢复后应正常转全量，错误 %v，提交 %d 次", err, b.calls)
	}
}

func TestResetRejectsRelease(t *testing.T) {
	p, b := playerWithResidual(t, false)
	p.Lock()
	defer p.Unlock()
	p.Status = player.StatusOffline
	released(p)
	if v, ok := manage.Load(p.Key()); !ok || v != p || p.Status != player.StatusOffline || p.Error != nil || b.calls != 2 {
		t.Fatal("重置失败应还原状态、保留玩家并跳过卸载")
	}
	b.err = nil
	released(p)
	if _, ok := manage.Load(p.Key()); ok || p.Updater != nil || b.calls != 3 {
		t.Fatal("恢复后应正常卸载")
	}
}
