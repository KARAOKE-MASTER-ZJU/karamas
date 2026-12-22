package server

import (
	"net/netip"
	"sync"

	"karamas/core/lan"
)

// forwardPeer 连接设备在本机时（乐播等转发端），放行它背后实际来取流的设备。
//
// 转发端只转发控制命令，来取流的是电视，来源不会等于连接设备。
type forwardPeer struct {
	network netip.Prefix
	mu      sync.Mutex
	peer    netip.Addr
}

// newForwardPeer 连接设备是本机网卡地址时，按那张网卡的网段启用；回环地址发给电视也用不上，不启用。
func newForwardPeer(interfaces []lan.Interface, device netip.Addr) *forwardPeer {
	if device.IsLoopback() {
		return nil
	}
	for _, i := range interfaces {
		if i.Prefix.Addr() != device {
			continue
		}
		if !i.Prefix.IsValid() {
			logger.Warnf("本机网卡缺少子网掩码，不放行本机转发端背后的设备：地址=%s", device)
			return nil
		}
		logger.Infof("连接设备在本机，放行同网段第一个带正确地址来取流的设备：网段=%s", i.Prefix)
		return &forwardPeer{network: i.Prefix}
	}
	return nil
}

// admits 调用方已确认请求带着本次连接的令牌。同网段的第一个来源记为取流设备，之后只放行它。
func (f *forwardPeer) admits(peer netip.Addr) bool {
	if f == nil || !f.network.Contains(peer) {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.peer.IsValid() {
		f.peer = peer
		logger.Infof("记下本机转发端背后的取流设备：来源=%s，网段=%s", peer, f.network)
	}
	return f.peer == peer
}
