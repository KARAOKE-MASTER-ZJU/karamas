// Package dlna 发现和控制 DLNA 设备。
package dlna

import (
	"context"

	"karamas/core/cast"
	"karamas/core/lan"
	"karamas/core/media/server"
	"karamas/core/settings"
)

// Device 一台 DLNA 设备。
type Device struct {
	Name     string
	Location string
	// UDN 描述中没有时为空，设备照常可用。
	UDN string
}

// Discover 搜索局域网设备，每确认一台可用设备调用一次 onDevice；没有设备时返回空列表。
func Discover(ctx context.Context, onDevice func(*Device)) ([]*Device, error) { panic("未移植") }

// DeviceFromURL 读取描述地址对应的设备。
func DeviceFromURL(ctx context.Context, location string) (*Device, error) { panic("未移植") }

// Placement 设备在本机上的情况，设备列表据此标注本机条目，并合并同一程序的多个地址。
type Placement struct {
	OnThisHost bool
	LeboBridge bool
	// Network 本机地址所在网络的类型，未知时为空。
	Network lan.Kind
	// Group 合并键，不需要合并时为空。
	Group string
	// Rank 组内推荐顺序，小的优先。
	Rank int
}

// Hosts 本机网卡地址和网络类型的快照，一次搜索共用一份。
type Hosts struct{}

func LoadHosts() *Hosts { panic("未移植") }

// Place 判断设备是否在本机上。
func (h *Hosts) Place(d *Device) Placement { panic("未移植") }

// Via 返回发现该设备时使用的网络类型，未知时为空。
func (h *Hosts) Via(d *Device) lan.Kind { panic("未移植") }

// NewCaster 创建投屏器；srv 由引擎关闭。
func NewCaster(device *Device, srv *server.Server, options *settings.DLNA) cast.Caster {
	panic("未移植")
}
