package errors

import (
	"github.com/hwcer/cosgo/values"
	"github.com/hwcer/gateway/gwcfg"
)

// updater 的业务错误已哨兵化(框架级 500 系,业务级 501~506;ErrCode* 换码变量已移除)。
// 项目定制错误码的正解:**init 期直接设置哨兵本体的 Code**(如
// updater.ErrItemNotEnough.Code = 202),运行期一律 Clone 带参 —— 码表集中在
// 项目启动期,不在调用点散落换码。yyds 框架自身不改 updater 的哨兵码;
// 框架错误码与项目码冲突时,由项目在 init 期统一规划。

var (
	ErrLogin            = values.Errorf(1, "not login")         //请重新登录
	ErrLocked           = values.Errorf(2, "wait a minute")     //请求太快等一会
	ErrReplaced         = values.Errorf(3, "Sign in elsewhere") //其他地方登录,被顶号
	ErrNotSelectRole    = values.Errorf(4, "not select role")   //请先选择角色
	ErrServerLimit      = values.Errorf(5, "server role limit") //服务器创角已满
	ErrMasterEmpty      = values.Errorf(6, "master url is empty")
	ErrRoleNotExist     = values.Errorf(10, "role not exist")            // 角色不存在
	ErrLoginWaiting     = values.Errorf(11, "Wait a moment")             //正在释放数据,需要等一会再登录
	ErrNeedResetSession = values.Errorf(12, "need reset session")        //跨天需要特殊处理
	ErrNeedGameMaster   = values.Errorf(13, "GM permission is required") //需要GM权限
	ErrNotOnline        = values.Errorf(14, "user not online")           //不在线
	ErrServerClosed     = values.Errorf(15, "server closed")
	ErrServerMaintain   = values.Errorf(gwcfg.ServerMaintainCode, "server maintain") //服务器维护中,由业务层置位;码值唯一出处 gwcfg(网关转发口直答同码,客户端表现一致)

	//本进程没有玩家容器(players.Standalone),却走到了要玩家数据的路径。
	//多半是把 Player 级的路由注册进了这类服务 —— 见 players.Standalone

	ErrServerStandalone = values.Errorf(17, "server has no player container")

	ErrLoginAgain    = values.Errorf(101, "please login again") //需要重新登录
	ErrLoginDisabled = values.Errorf(102, "disabled")           //账号禁用
	ErrDataNotExists = values.Errorf(104, "data not exists")    //数据库数据不存在
	ErrPlayerMax     = values.Errorf(105, "player max")         //房间已满
	ErrDataExists    = values.Errorf(106, "data exists")        //数据已经存在
	ErrRoleIsBan     = values.Errorf(110, "user is ban")        //账号被封
	ErrItemNotEnough = values.Errorf(120, "item not enough")    //道具,材料不足
	ErrTargetLimit   = values.Errorf(121, "target limit")       //任务目标未达成
	ErrPreTaskLimit  = values.Errorf(122, "pre task limit")     //前置任务没完成
	ErrArgEmpty      = values.Errorf(123, "args empty")         //参数不能为空
	ErrConfigEmpty   = values.Errorf(124, "config empty")
	ErrActiveDisable = values.Errorf(125, "active disable") //活动未开始
	ErrActiveExpired = values.Errorf(126, "active expired") //活动已经结束
	ErrItemNotExist  = values.Errorf(127, "item not exist")
	ErrITypeNotExist = values.Errorf(128, "itype not exist")
	ErrObjectIdEmpty = values.Errorf(129, "oid empty")

	ErrGoalNotAchieved = values.Errorf(130, "goal not achieved")
)
