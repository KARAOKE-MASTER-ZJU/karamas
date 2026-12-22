package lan

import (
	"net/netip"
	"testing"
)

func TestDevicesUseTheNetworkThatContainsThem(t *testing.T) {
	routes := parseRoutes([]Network{
		{Handle: 7, Addresses: []string{"192.168.1.23/24", "fe80::1%wlan0/64"}},
		{Handle: 9, Addresses: []string{"10.0.0.2/8", "10.8.0.2/16", "bad"}},
	})
	for target, want := range map[string]uint64{
		"192.168.1.200":        7,
		"::ffff:192.168.1.200": 7,
		"192.168.2.1":          0,
		"10.8.3.4":             9,
		"fe80::abcd":           7,
		"8.8.8.8":              0,
	} {
		if got := pick(routes, netip.MustParseAddr(target)); got != want {
			t.Errorf("%s：网络句柄 = %d，应为 %d", target, got, want)
		}
	}
}
