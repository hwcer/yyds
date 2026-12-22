package gomcp

import (
	"context"
	"testing"

	"github.com/hwcer/cosgo/phase"
)

func TestMaintainFollowsPhase(t *testing.T) {
	oldPhase, oldMaintain := phase.Get(), phase.Maintain()
	defer phase.Set(oldPhase)
	defer phase.Maintain(oldMaintain)
	phase.Set(phase.Started)
	for _, enable := range []bool{true, false} {
		if _, _, err := serverMaintain(context.Background(), nil, maintainArgs{Enable: &enable}); err != nil {
			t.Fatal(err)
		}
		s := serviceState()
		if phase.Maintain() != enable || s["maintain"] != enable || s["serviceable"] != !enable {
			t.Fatalf("维护开关与服务状态不一致 %v", s)
		}
	}
	phase.Set(phase.Stopping)
	if serviceState()["serviceable"] != false {
		t.Fatal("停服时不应对外服务")
	}
}
