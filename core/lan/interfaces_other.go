//go:build !android

package lan

import (
	"net"
	"net/netip"
)

// Interfaces 枚举本机网卡地址。
func Interfaces() ([]Interface, error) {
	list, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []Interface
	for _, ifi := range list {
		addrs, err := ifi.Addrs()
		if err != nil {
			// 枚举期间消失的网卡不影响其余网卡。
			continue
		}
		for _, addr := range addrs {
			network, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip, _ := netip.AddrFromSlice(network.IP)
			ones, _ := network.Mask.Size()
			out = append(out, Interface{ifi.Name, ifi.Flags, netip.PrefixFrom(ip.Unmap(), ones)})
		}
	}
	return out, nil
}
