// Package lan 建立发往局域网设备的连接，并保存宿主报告的网络信息。
//
// Android 开启双网分流时进程的默认网络会切到移动数据，发往设备的连接须按目标地址绑定到所在局域网；
// 目标不在已知局域网时交给系统路由，例如手机热点下的设备。
package lan

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"karamas/core/log"
)

var logger = log.New("LAN")

// Network 宿主报告的局域网：系统网络句柄和接口地址（地址/前缀长度）。
type Network struct {
	Handle    uint64   `json:"handle"`
	Addresses []string `json:"addresses"`
}

type route struct {
	handle uint64
	prefix netip.Prefix
}

var (
	routesMu sync.RWMutex
	routes   []route
	// 绑定失败只告警一次，网络变化后重新告警。
	bindWarned atomic.Bool
)

// SetNetworks 更新可用的局域网，在网络连接、断开或地址变化时调用。
func SetNetworks(networks []Network) {
	summary := make([]string, len(networks))
	for i, n := range networks {
		summary[i] = fmt.Sprintf("%d（%s）", n.Handle, strings.Join(n.Addresses, "，"))
	}
	logger.Infof("局域网：%s", strings.Join(summary, "；"))
	updated := parseRoutes(networks)
	routesMu.Lock()
	routes = updated
	routesMu.Unlock()
	bindWarned.Store(false)
}

func parseRoutes(networks []Network) []route {
	var out []route
	for _, n := range networks {
		for _, address := range n.Addresses {
			prefix, ok := parseAddress(address)
			if !ok {
				logger.Warnf("忽略无法识别的网络地址：%s", address)
				continue
			}
			out = append(out, route{n.Handle, prefix})
		}
	}
	return out
}

// parseAddress 解析“地址/前缀长度”。IPv6 链路本地地址可能带有 %接口名。
func parseAddress(value string) (netip.Prefix, bool) {
	address, bits, ok := strings.Cut(value, "/")
	if !ok {
		return netip.Prefix{}, false
	}
	address, _, _ = strings.Cut(address, "%")
	prefix, err := netip.ParsePrefix(address + "/" + bits)
	return prefix, err == nil
}

// pick 返回目标地址所在局域网的网络句柄，取前缀最长的一个；不在已知局域网时返回 0，表示由系统选择。
func pick(routes []route, target netip.Addr) uint64 {
	target = target.Unmap().WithZone("")
	handle, bits := uint64(0), -1
	for _, r := range routes {
		if r.prefix.Contains(target) && r.prefix.Bits() > bits {
			handle, bits = r.handle, r.prefix.Bits()
		}
	}
	return handle
}

// ControlFunc 在 socket 连接或绑定前调用，签名与 net.Dialer、net.ListenConfig 的 Control 一致。
type ControlFunc func(network, address string, c syscall.RawConn) error

// Control 返回让 socket 走 target 所在局域网的回调，用于监听和组播等目标不在地址里的 socket。
func Control(target netip.Addr) ControlFunc {
	return func(_, _ string, c syscall.RawConn) error {
		routesMu.RLock()
		handle := pick(routes, target)
		routesMu.RUnlock()
		return bind(c, handle, target)
	}
}

// bind 让 socket 使用指定的系统网络。绑定失败时保留系统默认路由，例如受 VPN 限制无法指定网络。
func bind(c syscall.RawConn, handle uint64, target netip.Addr) error {
	var bindErr error
	if err := c.Control(func(fd uintptr) { bindErr = bindNetwork(fd, handle) }); err != nil {
		return err
	}
	if bindErr == nil {
		return nil
	}
	if bindWarned.Swap(true) {
		logger.Debugf("无法为 %s 指定网络 %d：%v", target, handle, bindErr)
	} else {
		logger.Warnf("无法为 %s 指定网络 %d，改由系统选择：%v", target, handle, bindErr)
	}
	return nil
}

func dialControl(network, address string, c syscall.RawConn) error {
	target, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	return Control(target.Addr())(network, address, c)
}

// Client 发往局域网设备的客户端，按目标地址选择网络，不使用系统代理，也不跟随重定向。
// 复用连接，避免轮询时每次新建 TCP 连接拖垮设备的 UPnP 服务。请求期限由 ctx 决定。
var Client = &http.Client{
	Transport: &http.Transport{
		DialContext: (&net.Dialer{Control: dialControl}).DialContext,
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("局域网连接只支持 HTTP")
		},
		DisableCompression:  true,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}
