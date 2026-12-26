package context

import (
	"testing"

	"github.com/hwcer/cosgo/registry"
	"github.com/hwcer/cosrpc"
)

type innerRPC struct{ cosrpc.IContext }

func (innerRPC) ServiceMethod() string { return "inner" }

func TestRPCWithoutPlayerAccessDoesNotOccupy(t *testing.T) {
	svc := registry.NewService("/game", registry.NewRouter())
	svc.SetMethods([]string{"rpc"})
	ran := false
	if err := svc.Register(func(*Context) any {
		ran = true
		if got := Occupied(); got != 0 {
			t.Errorf("未访问玩家数据的 RPC 不应计数，实得 %d", got)
		}
		return nil
	}, "inner"); err != nil {
		t.Fatal(err)
	}
	svc.Range(func(node *registry.Node) bool {
		if _, err := handlerCaller(node, cosrpc.NewContext(innerRPC{})); err != nil {
			t.Fatal(err)
		}
		return false
	})
	if !ran {
		t.Fatal("内网 RPC 未执行")
	}
}
