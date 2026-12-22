package lan

import (
	"net/netip"
	"testing"
)

func TestDevicesUseTheNetworkThatContainsThem(t *testing.T) {
	prefix := netip.MustParsePrefix
	state := State{Networks: []Network{
		{Handle: 5, Kind: VPN, Addresses: []netip.Prefix{prefix("172.19.0.1/30")}},
		{Handle: 7, Kind: WiFi, Addresses: []netip.Prefix{prefix("192.168.1.23/24"), prefix("fe80::1/64")}},
		{Handle: 9, Kind: Ethernet, Addresses: []netip.Prefix{prefix("10.0.0.2/8"), prefix("10.8.0.2/16")}},
	}}
	for target, want := range map[string]uint64{
		"192.168.1.200":        7,
		"::ffff:192.168.1.200": 7,
		"192.168.2.1":          0,
		"10.8.3.4":             9,
		"fe80::abcd":           7,
		"172.19.0.2":           0,
		"8.8.8.8":              0,
	} {
		if got := state.handleFor(netip.MustParseAddr(target)); got != want {
			t.Errorf("%s：网络句柄 = %d，应为 %d", target, got, want)
		}
	}
}
