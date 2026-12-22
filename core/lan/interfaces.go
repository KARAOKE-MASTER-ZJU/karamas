package lan

import (
	"net"
	"net/netip"
)

// Interface 本机网卡的一个地址，同一网卡有多个地址时各占一项。
type Interface struct {
	Name  string
	Flags net.Flags
	// Prefix 地址和子网前缀，IPv4 映射地址已还原。
	Prefix netip.Prefix
}
