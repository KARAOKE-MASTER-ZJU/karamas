// Package lan 建立发往局域网设备的连接，并保存宿主报告的网络信息。
//
// Android 开启双网分流时进程的默认网络会切到移动数据，发往设备的连接须按目标地址绑定到所在局域网；
// 目标不在已知局域网时交给系统路由，例如手机热点下的设备。
package lan

import "net/http"

// Network 宿主报告的局域网：系统网络句柄和接口地址（地址/前缀长度）。
type Network struct {
	Handle    uint64   `json:"handle"`
	Addresses []string `json:"addresses"`
}

// SetNetworks 更新可用的局域网，在网络连接、断开或地址变化时调用。
func SetNetworks(networks []Network) { panic("未移植") }

// Kind 系统给出的网络类型。
type Kind string

const (
	WiFi     Kind = "wifi"
	Ethernet Kind = "ethernet"
	Hotspot  Kind = "hotspot"
	Cellular Kind = "cellular"
	VPN      Kind = "vpn"
)

// HostNetwork 本机网络的类型和接口地址（地址/前缀长度）。
type HostNetwork struct {
	Kind      Kind     `json:"kind"`
	Addresses []string `json:"addresses"`
}

// SetHostNetworks 更新本机网络类型。
func SetHostNetworks(networks []HostNetwork) { panic("未移植") }

// SetHotspotInterfaces 更新系统报告的 Wi-Fi 热点网卡名。
func SetHotspotInterfaces(names []string) { panic("未移植") }

// Client 发往局域网设备的客户端，按目标地址选择网络，不使用系统代理。
var Client = &http.Client{}
