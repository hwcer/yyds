package context

import (
	"strings"
	"testing"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/registry"
	"github.com/hwcer/yyds/errors"
)

func TestRouteClasses(t *testing.T) {
	old := routeClasses
	defer func() { routeClasses = old }()
	defer phase.Set(phase.Get())
	defer phase.Maintain(phase.Maintain())
	defer phase.Restrict(phase.Restrict())
	phase.Set(phase.Init)
	phase.Maintain(false)
	phase.Restrict(false)
	routeClasses = map[string]RouteClass{}
	svc := registry.NewService("/game", registry.NewRouter())
	svc.SetMethods([]string{"rpc"})
	nodes := map[string]*registry.Node{}
	for _, path := range []string{"handle/start", "handle/finish", "handle/get", "handle/ping", "handle/unknown", "inner"} {
		if err := svc.Register(func(*Context) any { return nil }, path); err != nil {
			t.Fatal(err)
		}
	}
	svc.Range(func(n *registry.Node) bool { nodes[n.Name()] = n; return true })
	for path, class := range map[string]RouteClass{
		"start": RouteOpen, "finish": RouteSettle, "get": RouteQuery, "ping": RouteHeartbeat,
	} {
		if err := ClassifyRoutes(class, "/game/handle/"+path); err != nil {
			t.Fatal(err)
		}
	}
	if err := ClassifyRoutes(RouteQuery, "/game/handle/start"); err == nil {
		t.Fatal("类别冲突应报错")
	}
	if err := CheckRouteClasses(svc); err == nil || !strings.Contains(err.Error(), "unknown") || strings.Contains(err.Error(), "inner") {
		t.Fatalf("应只报告遗漏的客户端路径，实得 %v", err)
	}
	phase.Set(phase.Started)
	if err := checkRoute(nodes["/game/handle/unknown"]); err != nil {
		t.Fatal(err)
	}
	phase.Restrict(true)
	for _, path := range []string{"start", "unknown", "finish", "get", "ping"} {
		n := nodes["/game/handle/"+path]
		if n == nil {
			t.Fatal(path)
		}
		var want error
		if path == "start" || path == "unknown" {
			want = errors.ErrServerMaintain
		}
		if err := checkRoute(n); err != want {
			t.Fatalf("%s 实得 %v，期望 %v", path, err, want)
		}
	}
	if err := ClassifyRoutes(RouteQuery, "/game/handle/unknown"); err == nil {
		t.Fatal("运行期不能修改类别")
	}
	phase.Maintain(true)
	if err := checkRoute(nodes["/game/handle/finish"]); err != errors.ErrServerMaintain {
		t.Fatal(err)
	}
	phase.Set(phase.Stopping)
	if err := checkRoute(nodes["/game/handle/finish"]); err != errors.ErrServerClosed {
		t.Fatal(err)
	}
}
