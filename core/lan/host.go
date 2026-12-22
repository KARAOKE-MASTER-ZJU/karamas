package lan

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
)

// Kind 系统给出的网络类型。手机自己开的 Wi-Fi 热点只有系统报告了共享网卡时才有类型。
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

// HostAddress 本机的一个地址和所在网络的类型。
type HostAddress struct {
	Addr netip.Addr
	Kind Kind
}

var host struct {
	sync.RWMutex
	addresses []HostAddress
	hotspots  []string
}

// SetHostNetworks 更新本机网络类型，在网络连接、断开、类型或地址变化时调用。
func SetHostNetworks(networks []HostNetwork) {
	var updated []HostAddress
	for _, n := range networks {
		for _, address := range n.Addresses {
			if prefix, ok := parseAddress(address); ok {
				updated = append(updated, HostAddress{prefix.Addr().Unmap(), n.Kind})
			}
		}
	}
	host.Lock()
	defer host.Unlock()
	if slices.Equal(host.addresses, updated) {
		return
	}
	host.addresses = updated
	summary := make([]string, len(updated))
	for i, a := range updated {
		summary[i] = fmt.Sprintf("%s=%s", a.Addr, a.Kind)
	}
	logger.Infof("本机网络类型：%s", strings.Join(summary, "，"))
}

// HostAddresses 返回当前报告的本机地址和网络类型。
func HostAddresses() []HostAddress {
	host.RLock()
	defer host.RUnlock()
	return slices.Clone(host.addresses)
}

// SetHotspotInterfaces 更新系统报告的 Wi-Fi 热点网卡名。地址在读取时按网卡名查，热点刚开启时可能还没分配。
func SetHotspotInterfaces(names []string) {
	host.Lock()
	defer host.Unlock()
	if slices.Equal(host.hotspots, names) {
		return
	}
	host.hotspots = slices.Clone(names)
	logger.Infof("Wi-Fi 热点网卡：%s", strings.Join(names, "，"))
}

// HotspotInterfaces 返回当前报告的 Wi-Fi 热点网卡名。
func HotspotInterfaces() []string {
	host.RLock()
	defer host.RUnlock()
	return slices.Clone(host.hotspots)
}
