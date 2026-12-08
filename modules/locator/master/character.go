package master

import (
	"fmt"

	"github.com/hwcer/cosgo/registry"
	"github.com/hwcer/cosgo/times"
	"github.com/hwcer/cosgo/values"
	"github.com/hwcer/cosmo"
	"github.com/hwcer/cosweb"
	"github.com/hwcer/yyds/modules/locator/model"
)

func init() {
	_ = Service.Register(&Character{})
}

type Character struct {
}

func (this *Character) Caller(node *registry.Node, c *cosweb.Context) interface{} {
	method := node.Method()
	f := method.(func(*Character, *cosweb.Context) interface{})
	return f(this, c)
}

type CharacterPageArgs struct {
	*cosmo.Paging
	Sid   int32  `json:"sid"`
	Key   string `json:"key"`   //查询字段名
	Value string `json:"value"` //查询值
	//时间窗过滤（管理端角色列表）：字段二选一，范围闭区间
	TimeField string `json:"timeField"` //create / online，空 = 不筛
	STime     int64  `json:"stime"`     //窗口起（unix 秒，0 = 不限）
	ETime     int64  `json:"etime"`     //窗口止（unix 秒，0 = 不限）
}

var characterAllowedKeys = map[string]bool{
	"uid": true, "guid": true, "name": true, "sid": true, "lv": true,
}

// characterAllowedTimeFields 时间窗过滤字段白名单——键名来自模型字段，不进
// characterAllowedKeys（那组是等值过滤的键）。
var characterAllowedTimeFields = map[string]bool{
	"create": true, "online": true,
}

func (this *Character) Page(c *cosweb.Context) any {
	args := &CharacterPageArgs{}
	if err := c.Bind(args); err != nil {
		return err
	}
	args.Paging.Rows = make([]*model.Character, 0)
	tx := db.Order("online", -1)
	if args.Sid != 0 {
		tx = tx.Where("sid = ?", args.Sid)
	}
	args.Paging.Init(1000)
	if args.Key != "" && args.Value != "" {
		if !characterAllowedKeys[args.Key] {
			return values.Errorf(0, "invalid query key: %s", args.Key)
		}
		//🔴 查询按 bson 名:json 的 uid 映射的是 _id,直接拿 "uid" 查匹配不到字段
		if args.Key == "uid" {
			args.Key = "_id"
		}
		tx = tx.Where(fmt.Sprintf("%s = ?", args.Key), args.Value)
	}
	if args.TimeField != "" {
		if !characterAllowedTimeFields[args.TimeField] {
			return values.Errorf(0, "invalid time field: %s", args.TimeField)
		}
		if args.STime > 0 {
			tx = tx.Where(fmt.Sprintf("%s >= ?", args.TimeField), args.STime)
		}
		if args.ETime > 0 {
			tx = tx.Where(fmt.Sprintf("%s <= ?", args.TimeField), args.ETime)
		}
	}
	if tx = tx.Page(args.Paging); tx.Error != nil {
		return values.Error(tx.Error)
	}
	return args.Paging
}

// Find 根据guid查询角色列表,隐藏已删除(账号视图,与业务侧 handle.Find 同口径)。
// 管理端要定位/恢复已删除角色走 Page(guid 是等值过滤白名单键,能搜到全量)→ Status
func (this *Character) Find(c *cosweb.Context) any {
	guid := c.GetString("guid")
	if guid == "" {
		return values.Errorf(0, "guid is required")
	}
	reply := make([]*model.Character, 0)
	tx := db.Order("update", -1)
	tx = tx.Where("guid = ? AND status != ?", guid, model.CharacterStatusDeleted).Find(&reply)
	if tx.Error != nil {
		return values.Error(tx.Error)
	}
	return reply
}

// Status 设置角色状态(管理端:锁定/解锁/软删除/恢复)。
//
// 状态的唯一写入口——Update(handle 侧)只回写 update/attach,业务请求带不动 status;
// 锁定与删除是运营决策,只能从管理端来。恢复(置回 None)同样走这里。
type CharacterStatusArgs struct {
	Uid    string                `json:"uid"`
	Status model.CharacterStatus `json:"status"`
}

func (this *Character) Status(c *cosweb.Context) any {
	args := &CharacterStatusArgs{}
	if err := c.Bind(args); err != nil {
		return err
	}
	if args.Uid == "" {
		return values.Errorf(0, "uid is required")
	}
	switch args.Status {
	case model.CharacterStatusNone, model.CharacterStatusLocked, model.CharacterStatusDeleted:
	default:
		return values.Errorf(0, "invalid status: %d", args.Status)
	}
	u := map[string]any{
		"status": args.Status,
		"update": times.Now().Unix(),
	}
	//🔴 先查后改:Update 的 RowsAffected 是 ModifiedCount,重设同值时为 0——
	//拿它判 not found 会把幂等重设误报成"角色不存在"。管理端操作,多一次主键点查无妨
	v := &model.Character{}
	if tx := db.Select("_id").Find(v, args.Uid); tx.Error != nil {
		return values.Error(tx.Error)
	} else if tx.RowsAffected == 0 {
		return values.Errorf(0, "character not found: %s", args.Uid)
	}
	if tx := db.Model(&model.Character{}).Where("_id = ?", args.Uid).Update(u); tx.Error != nil {
		return values.Error(tx.Error)
	}
	return true
}
