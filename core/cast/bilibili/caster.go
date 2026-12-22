// Package bilibili 控制小电视投屏，并接收设备回传的播放状态。
package bilibili

import (
	"context"

	"karamas/core/bilibili"
	"karamas/core/cast"
	"karamas/core/model"
)

// Device 一台在线的投屏设备，JSON 字段名与页面约定一致。
type Device struct{}

// Devices 查询账号下在线的投屏设备。
func Devices(ctx context.Context, session *bilibili.Session) ([]Device, error) { panic("未移植") }

// NewCaster 创建投屏器并开始接收设备回传，Close 停止接收。
func NewCaster(session *bilibili.Session, deviceBUVID, senderBUVID string, quality model.Quality) cast.Caster {
	panic("未移植")
}
