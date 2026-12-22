package lan

import (
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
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

// Network 本机连接的一个网络。
type Network struct {
	// Handle android_setsocknetwork 使用的句柄。
	Handle uint64 `json:"handle"`
	// Kind 系统没有给出时为空。
	Kind Kind `json:"kind"`
	// Addresses 本机在该网络上的地址和子网前缀。
	Addresses []netip.Prefix `json:"addresses"`
}

// State 宿主报告的全部网络信息，只有 Android 会报告。
type State struct {
	Networks []Network `json:"networks"`
	// Internet 承载联网请求的系统网络，0 表示由系统选择。
	//
	// Android 的 bindProcessToNetwork 只影响经过系统 C 库的连接，Go 直接调用系统接口，要逐个绑定。
	Internet uint64 `json:"internet"`
	// Hotspots 正在共享的 Wi-Fi 热点网卡名。地址在读取时按网卡名查，热点刚开启时可能还没分配。
	Hotspots []string `json:"hotspots"`
}

var current atomic.Pointer[State]

// Current 返回最近一次报告的网络信息，其中的切片由各处共用，不能修改。
func Current() State {
	if s := current.Load(); s != nil {
		return *s
	}
	return State{}
}

// Update 替换网络信息，在网络连接、断开、类型或地址变化时调用。
func Update(next State) {
	// 没有类型的网络不参与选择，也不标注。
	next.Networks = slices.DeleteFunc(next.Networks, func(n Network) bool { return n.Kind == "" })
	previous := Current()
	current.Store(&next)
	bindWarned.Store(false)
	if !reflect.DeepEqual(previous.Networks, next.Networks) {
		summary := make([]string, len(next.Networks))
		for i, n := range next.Networks {
			summary[i] = fmt.Sprintf("%s %d %v", n.Kind, n.Handle, n.Addresses)
		}
		logger.Infof("本机网络：%s", strings.Join(summary, "；"))
	}
	if previous.Internet != next.Internet {
		route := "系统默认网络"
		if next.Internet != 0 {
			route = "移动数据"
		}
		logger.Infof("联网请求走%s", route)
	}
	if !slices.Equal(previous.Hotspots, next.Hotspots) {
		logger.Infof("Wi-Fi 热点网卡：%s", strings.Join(next.Hotspots, "，"))
	}
}

// KindOf 返回本机地址所在网络的类型，未知时为空。
func (s State) KindOf(addr netip.Addr) Kind {
	for _, n := range s.Networks {
		if slices.ContainsFunc(n.Addresses, func(p netip.Prefix) bool { return p.Addr() == addr }) {
			return n.Kind
		}
	}
	return ""
}

// handleFor 返回目标地址所在局域网的网络句柄，取前缀最长的一个；不在已知局域网时返回 0，表示由系统选择。
func (s State) handleFor(target netip.Addr) uint64 {
	target = target.Unmap().WithZone("")
	handle, bits := uint64(0), -1
	for _, n := range s.Networks {
		if n.Kind != WiFi && n.Kind != Ethernet {
			continue
		}
		for _, p := range n.Addresses {
			if p.Contains(target) && p.Bits() > bits {
				handle, bits = n.Handle, p.Bits()
			}
		}
	}
	return handle
}
