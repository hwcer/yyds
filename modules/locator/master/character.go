package master

import (
	"fmt"

	"github.com/hwcer/cosgo/registry"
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

func (this *Character) Page(c *cosweb.Context) interface{} {
	args := &CharacterPageArgs{}
	if err := c.Bind(args); err != nil {
		return err
	}
	args.Paging.Rows = make([]*model.Character, 0)
	tx := db.Order("online", -1)
	if args.Sid != 0 {
		tx = tx.Where("sid = ?", args.Sid)
	}
	args.Paging.Init(100)
	if args.Key != "" && args.Value != "" {
		if !characterAllowedKeys[args.Key] {
			return values.Errorf(0, "invalid query key: %s", args.Key)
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

// Find 根据guid查询角色列表
func (this *Character) Find(c *cosweb.Context) interface{} {
	guid := c.GetString("guid")
	if guid == "" {
		return values.Errorf(0, "guid is required")
	}
	reply := make([]*model.Character, 0)
	tx := db.Order("update", -1)
	tx = tx.Where("guid = ?", guid).Find(&reply)
	if tx.Error != nil {
		return values.Error(tx.Error)
	}
	return reply
}
