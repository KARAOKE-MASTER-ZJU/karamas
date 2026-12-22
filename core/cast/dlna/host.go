package dlna

import (
	"net/netip"
	"net/url"
	"slices"

	"karamas/core/lan"
)

// 乐播 SDK 的 DLNA 接收端固定监听的端口。
const leboPort = "38521"

// Placement 设备在本机上的情况，设备列表据此标注本机条目，并合并同一程序的多个地址。
//
// 乐播等投屏 App 会在本机开启转发端，只把控制命令转给电视，电视自己来取流，访问不到本机的反向代理地址。
type Placement struct {
	OnThisHost bool
	LeboBridge bool
	// Network 本机地址所在网络的类型，未知时为空。
	Network lan.Kind
	// Group 合并键：在本机且有 UDN 时是 UDN，否则为空。别的机器上的设备可能撞 UDN，不合并。
	Group string
	// Rank 组内推荐顺序，小的优先。
	Rank int
}

// Hosts 本机网卡地址和网络类型的快照，一次搜索共用一份。
type Hosts struct {
	addresses map[netip.Addr]bool
	networks  []lan.HostAddress
}

// LoadHosts 枚举本机网卡地址；失败时视为没有本机地址，只影响标记，不影响搜索。
func LoadHosts() *Hosts {
	interfaces, err := lan.Interfaces()
	if err != nil {
		discoveryLog.Warnf("枚举网卡失败，无法识别本机设备：错误=%v", err)
	}
	return newHosts(interfaces, lan.HostAddresses(), lan.HotspotInterfaces())
}

func newHosts(interfaces []lan.Interface, networks []lan.HostAddress, hotspots []string) *Hosts {
	h := &Hosts{addresses: make(map[netip.Addr]bool), networks: networks}
	for _, i := range interfaces {
		addr := i.Prefix.Addr()
		h.addresses[addr] = true
		// 只按系统报告的热点网卡名对应，不按名字猜。
		if slices.Contains(hotspots, i.Name) {
			h.networks = append(h.networks, lan.HostAddress{Addr: addr, Kind: lan.Hotspot})
		}
	}
	return h
}

// Place 判断设备是否在本机上。
func (h *Hosts) Place(d *Device) Placement {
	addr, port, ok := locationAddress(d.Location)
	if !ok {
		return Placement{Rank: rank("")}
	}
	p := Placement{OnThisHost: addr.IsLoopback() || h.addresses[addr], Network: h.kind(addr)}
	p.Rank = rank(p.Network)
	if p.OnThisHost {
		p.Group = d.UDN
		if p.LeboBridge = port == leboPort; p.LeboBridge {
			discoveryLog.Infof("识别为本机乐播转发端：地址=%s:%s", addr, port)
		}
	}
	return p
}

// Via 返回发现该设备时使用的网络类型，未知时为空。
func (h *Hosts) Via(d *Device) lan.Kind { return h.kind(d.via) }

func (h *Hosts) kind(addr netip.Addr) lan.Kind {
	for _, n := range h.networks {
		if n.Addr == addr {
			return n.Kind
		}
	}
	return ""
}

// rank 电视能连上来的局域网优先，WLAN 在热点之前；移动数据和 VPN 上的地址电视多半够不着。
func rank(kind lan.Kind) int {
	switch kind {
	case lan.WiFi, lan.Ethernet:
		return 0
	case lan.Hotspot:
		return 1
	case lan.Cellular:
		return 3
	case lan.VPN:
		return 4
	default:
		return 2
	}
}

// locationAddress 只认 IP 形式的主机；SSDP 返回的描述地址都是 IP。
func locationAddress(location string) (addr netip.Addr, port string, ok bool) {
	u, err := url.Parse(location)
	if err != nil {
		return netip.Addr{}, "", false
	}
	addr, err = netip.ParseAddr(u.Hostname())
	return addr.Unmap(), u.Port(), err == nil
}
