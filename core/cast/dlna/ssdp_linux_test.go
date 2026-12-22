package dlna

import (
	"syscall"
	"testing"
)

// 多网卡时只绑定源地址不够，组播仍会沿默认路由发出。
func TestProbeSendsMulticastThroughItsOwnInterface(t *testing.T) {
	conn, err := openProbe(t.Context(), loopback)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var egress [4]byte
	if err := configure(raw, func(s socketHandle) (err error) {
		egress, err = syscall.GetsockoptInet4Addr(s, syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF)
		return err
	}); err != nil || egress != loopback.As4() {
		t.Fatalf("组播出口 = %v，错误 = %v", egress, err)
	}
}
