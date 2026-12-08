package model

import (
	"fmt"

	"github.com/hwcer/cosgo/times"
	"github.com/hwcer/cosgo/values"
)

func init() {
	db.Register(&Character{})
}

// CharacterStatus 账号状态
type CharacterStatus int8

var (
	CharacterStatusNone    CharacterStatus = 0
	CharacterStatusLocked  CharacterStatus = 1 //锁定
	CharacterStatusDeleted CharacterStatus = 2 //删除
)

type Character struct {
	Uid    string          `json:"uid" bson:"_id"`
	Sid    int32           `json:"sid" bson:"sid"`                          //服务器ID
	Guid   string          `bson:"guid" json:"guid" index:""`               //账号ID
	Online int64           `json:"online" bson:"online" index:""`           //最后登陆时间（管理端默认排序/时间窗过滤走索引）
	Update int64           `json:"update,omitempty" bson:"update" `         //最后更新时间
	Create int64           `json:"create,omitempty" bson:"create" index:""` //创建时间（管理端时间窗过滤走索引）
	Status CharacterStatus `json:"status" bson:"status" `                   //账号状态
	Attach values.Values   `json:"attach,omitempty" bson:"attach" `         // lv name ...
}

func (this *Character) SetAttach(k string, v any) {
	if this.Attach == nil {
		this.Attach = values.Values{}
	}
	this.Attach.Set(k, v)
}

func (this *Character) GetUpdate() map[string]any {
	r := make(map[string]any)
	r["update"] = times.Now().Unix()
	for k, v := range this.Attach {
		rk := fmt.Sprintf("attach.%v", k)
		r[rk] = v
	}

	return r
}
