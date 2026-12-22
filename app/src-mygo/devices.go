package main

import (
	"context"

	"github.com/egoist/mygo"

	"karamas/core/bilibili"
	castbili "karamas/core/cast/bilibili"
	"karamas/core/cast/dlna"
	"karamas/core/lan"
)

// deviceInfo 设备列表的一项，不把协议对象暴露给页面。
type deviceInfo struct {
	Name     string `json:"name"`
	Location string `json:"location"`
	// OnThisHost 描述地址是本机网卡地址（含回环），不是局域网里的另一台机器。
	OnThisHost bool `json:"onThisHost"`
	// LeboBridge 本机乐播等投屏 App 的转发端，电视访问不到本机反向代理。
	LeboBridge bool `json:"leboBridge"`
	// HostNetwork 本机地址所在网络的类型；不在本机或系统没给出类型时为 null。
	HostNetwork *lan.Kind `json:"hostNetwork"`
	// HostGroup 同一程序多个地址的合并键，不参与合并时为 null。
	HostGroup *string `json:"hostGroup"`
	// HostRank 组内推荐顺序，小的优先。
	HostRank int `json:"hostRank"`
	// ViaNetwork 搜索时从本机哪种网络收到它的回应；未知时为 null。
	ViaNetwork *lan.Kind `json:"viaNetwork"`
}

func networkKind(kind lan.Kind) *lan.Kind {
	if kind == "" {
		return nil
	}
	return &kind
}

func newDeviceInfo(device *dlna.Device, hosts *dlna.Hosts) deviceInfo {
	placement := hosts.Place(device)
	return deviceInfo{
		Name:        device.Name,
		Location:    device.Location,
		OnThisHost:  placement.OnThisHost,
		LeboBridge:  placement.LeboBridge,
		HostNetwork: networkKind(placement.Network),
		HostGroup:   nonEmpty(placement.Group),
		HostRank:    placement.Rank,
		ViaNetwork:  networkKind(hosts.Via(device)),
	}
}

// DiscoverDlnaDevices 搜索局域网设备，每确认一台就发给页面，最后返回完整列表。
func (a *App) DiscoverDlnaDevices(ctx context.Context, _ emptyArgs, onDevice *mygo.Channel[deviceInfo]) ([]deviceInfo, error) {
	if err := ensureNetworkAccess(ctx); err != nil {
		return nil, err
	}
	defer acquireMulticast(ctx)()
	hosts := dlna.LoadHosts()
	devices, err := dlna.Discover(ctx, func(device *dlna.Device) {
		_ = onDevice.Send(newDeviceInfo(device, hosts))
	})
	if err != nil {
		return nil, err
	}
	list := make([]deviceInfo, len(devices))
	for i, device := range devices {
		list[i] = newDeviceInfo(device, hosts)
	}
	return list, nil
}

// DiscoverDlnaDevice 通过设备描述地址获取设备。
func (a *App) DiscoverDlnaDevice(ctx context.Context, args struct {
	URL string `json:"url"`
}) (*deviceInfo, error) {
	if _, err := httpURL(args.URL); err != nil {
		return nil, err
	}
	if err := ensureNetworkAccess(ctx); err != nil {
		return nil, err
	}
	device, err := dlna.DeviceFromURL(ctx, args.URL)
	if err != nil {
		return nil, err
	}
	info := newDeviceInfo(device, dlna.LoadHosts())
	return &info, nil
}

// ListBilibiliDevices 查询账号下在线的投屏设备。
func (a *App) ListBilibiliDevices(ctx context.Context, args struct {
	Session bilibili.Session `json:"session"`
}) ([]castbili.Device, error) {
	devices, err := castbili.Devices(ctx, &args.Session)
	return devices, withCode("BILIBILI_ERROR", err)
}
