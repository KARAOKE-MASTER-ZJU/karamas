// Package dlna 发现和控制 DLNA 设备。
package dlna

import (
	"karamas/core/cast"
	"karamas/core/media/server"
	"karamas/core/settings"
)

// NewCaster 创建投屏器；srv 由引擎关闭。
func NewCaster(device *Device, srv *server.Server, options *settings.DLNA) cast.Caster {
	panic("未移植")
}
