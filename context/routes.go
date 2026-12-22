package context

import (
	"fmt"
	"sort"
	"strings"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/registry"
	"github.com/hwcer/gateway/gwcfg"
	"github.com/hwcer/yyds/errors"
	"github.com/hwcer/yyds/players"
)

// RouteClass 客户端路由的停服准入类别。零值表示未标注。
type RouteClass uint8

const (
	RouteOpen RouteClass = iota + 1 //新开场次、下单、领取票据等
	RouteSettle
	RouteQuery
	RouteHeartbeat
)

var routeClasses = make(map[string]RouteClass)

// ClassifyRoutes 标注完整路由名，与 Service.Paths() 一致。仅启动期单线程调用。
func ClassifyRoutes(class RouteClass, paths ...string) error {
	if phase.Sealed() {
		return fmt.Errorf("启动完成后不能修改路由类别")
	}
	if class < RouteOpen || class > RouteHeartbeat {
		return fmt.Errorf("无效路由类别 %d", class)
	}
	for _, path := range paths {
		if old := routeClasses[path]; old != 0 && old != class {
			return fmt.Errorf("路由 %s 类别冲突 %d 和 %d", path, old, class)
		}
	}
	for _, path := range paths {
		routeClasses[path] = class
	}
	return nil
}

// CheckRouteClasses 供注册完成后的完整性测试使用。内网路径与 handlerCaller 一样跳过。
func CheckRouteClasses(services ...*registry.Service) error {
	if len(services) == 0 {
		services = []*registry.Service{Service}
	}
	var missing []string
	for _, svc := range services {
		for _, path := range svc.Paths() {
			method := strings.TrimPrefix(path, svc.Name())
			if gwcfg.HasServiceMethod(method) && routeClasses[path] == 0 {
				missing = append(missing, path)
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return fmt.Errorf("客户端路由未标注类别 %s", strings.Join(missing, ", "))
}

func checkRoute(node *registry.Node) error {
	if err := players.Serviceable(); err != nil {
		return err
	}
	if phase.Restrict() {
		switch routeClasses[node.Name()] {
		case RouteSettle, RouteQuery, RouteHeartbeat:
		default:
			return errors.ErrServerMaintain
		}
	}
	return nil
}
