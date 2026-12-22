//go:build android

package lan

/*
#include <ifaddrs.h>
*/
import "C"

import (
	"math/bits"
	"net"
	"net/netip"
	"syscall"
	"unsafe"
)

// Interfaces 枚举本机网卡地址。Android 11 起应用不能用 net.Interfaces 读取网卡，改用系统的 getifaddrs。
func Interfaces() ([]Interface, error) {
	var list *C.struct_ifaddrs
	if r, err := C.getifaddrs(&list); r != 0 {
		return nil, err
	}
	defer C.freeifaddrs(list)
	var out []Interface
	for p := list; p != nil; p = p.ifa_next {
		addr, ok := sockaddrIP(unsafe.Pointer(p.ifa_addr))
		if !ok {
			continue
		}
		// 缺少子网掩码时前缀长度为 -1，Prefix 无效但地址仍可读取。
		ones := -1
		if mask, ok := sockaddrIP(unsafe.Pointer(p.ifa_netmask)); ok {
			ones = 0
			for _, b := range mask.AsSlice() {
				ones += bits.OnesCount8(b)
			}
		}
		out = append(out, Interface{C.GoString(p.ifa_name), interfaceFlags(uint32(p.ifa_flags)), netip.PrefixFrom(addr, ones)})
	}
	return out, nil
}

func sockaddrIP(p unsafe.Pointer) (netip.Addr, bool) {
	if p == nil {
		return netip.Addr{}, false
	}
	switch (*syscall.RawSockaddr)(p).Family {
	case syscall.AF_INET:
		return netip.AddrFrom4((*syscall.RawSockaddrInet4)(p).Addr), true
	case syscall.AF_INET6:
		return netip.AddrFrom16((*syscall.RawSockaddrInet6)(p).Addr), true
	}
	return netip.Addr{}, false
}

func interfaceFlags(raw uint32) net.Flags {
	var flags net.Flags
	for _, f := range [...]struct {
		raw  uint32
		flag net.Flags
	}{
		{syscall.IFF_UP, net.FlagUp},
		{syscall.IFF_RUNNING, net.FlagRunning},
		{syscall.IFF_BROADCAST, net.FlagBroadcast},
		{syscall.IFF_LOOPBACK, net.FlagLoopback},
		{syscall.IFF_POINTOPOINT, net.FlagPointToPoint},
		{syscall.IFF_MULTICAST, net.FlagMulticast},
	} {
		if raw&f.raw != 0 {
			flags |= f.flag
		}
	}
	return flags
}
