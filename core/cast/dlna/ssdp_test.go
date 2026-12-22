package dlna

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"karamas/core/lan"
)

var loopback = netip.MustParseAddr("127.0.0.1")

func TestSearchUsesActiveMulticastIPv4Addresses(t *testing.T) {
	const active = net.FlagUp | net.FlagRunning | net.FlagMulticast
	make := func(name, addr string, flags net.Flags) lan.Interface {
		return lan.Interface{Name: name, Flags: flags, Prefix: netip.PrefixFrom(netip.MustParseAddr(addr), 24)}
	}
	wifi, ethernet := make("wifi", "192.168.1.2", active), make("ethernet", "10.0.0.2", active)
	candidates := []lan.Interface{wifi, wifi, ethernet, make("ipv6", "fe80::1", active)}
	for _, flags := range []net.Flags{
		active &^ net.FlagUp, active &^ net.FlagRunning, active &^ net.FlagMulticast,
		active | net.FlagLoopback, active | net.FlagPointToPoint,
	} {
		candidates = append(candidates, make("excluded", "10.1.0.2", flags))
	}
	for _, addr := range []string{"127.0.0.1", "0.0.0.0", "255.255.255.255", "239.1.2.3"} {
		candidates = append(candidates, make("excluded", addr, active))
	}
	if got := searchInterfaces(candidates); !slices.Equal(got, []lan.Interface{wifi, ethernet}) {
		t.Fatalf("选中网卡 = %+v", got)
	}
}

func response(location string) string {
	return fmt.Sprintf("HTTP/1.1 200 OK\r\nlocation: %s\r\nst: ssdp:all\r\nUSN: uuid:fixture\r\n\r\n", location)
}

func TestReplyHeadersAreCaseInsensitive(t *testing.T) {
	const location = "http://127.0.0.1:80/description.xml?token=secret"
	r, err := parseReply([]byte(response(location)))
	if err != nil || r != (reply{location, "ssdp:all", "uuid:fixture"}) {
		t.Fatalf("回应 = %+v，错误 = %v", r, err)
	}
}

func TestMalformedRepliesAreRejected(t *testing.T) {
	for _, raw := range []string{
		"\xff",
		"NOTIFY * HTTP/1.1\r\n\r\n",
		"HTTP/1.1 200 OK\r\nST: ssdp:all\r\n\r\n",
		response("file:///secret"),
		"HTTP/1.1 200 OK\r\nLOCATION: http://host/a\r\nlocation: http://host/b\r\n\r\n",
	} {
		if _, err := parseReply([]byte(raw)); err == nil {
			t.Errorf("应拒绝 %q", raw)
		}
	}
}

func TestOnlyOnlineRenderersAreAnnounced(t *testing.T) {
	const (
		mediaRenderer = "urn:schemas-upnp-org:device:MediaRenderer:1"
		location      = "http://192.0.2.2:49152/description.xml"
	)
	announce := func(nt, nts, location string) string {
		return fmt.Sprintf("NOTIFY * HTTP/1.1\r\nnT: %s\r\nnts: %s\r\nlocation: %s\r\n\r\n", nt, nts, location)
	}
	for packet, want := range map[string]bool{
		announce(mediaRenderer, "ssdp:alive", location):                                true,
		announce("urn:schemas-upnp-org:service:AVTransport:2", "ssdp:alive", location): true,
		announce(mediaRenderer, "ssdp:byebye", location):                               false,
		announce("upnp:rootdevice", "ssdp:alive", location):                            false,
		announce(mediaRenderer, "ssdp:alive", "file:///description.xml"):               false,
		response(location): false,
	} {
		if got, ok := parseAnnouncement([]byte(packet)); ok != want || ok && got != location {
			t.Errorf("%q：地址 = %q，接受 = %v", packet, got, ok)
		}
	}
}

// ssdpServer 启动本机 UDP 服务，对每个搜索请求调用 handle，测试结束时关闭。
func ssdpServer(t *testing.T, handle func(request string, from netip.AddrPort, reply func(string))) netip.AddrPort {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { conn.Close(); <-done })
	go func() {
		defer close(done)
		buffer := make([]byte, 2048)
		for {
			n, from, err := conn.ReadFromUDPAddrPort(buffer)
			if err != nil {
				return
			}
			handle(string(buffer[:n]), from, func(packet string) { conn.WriteToUDPAddrPort([]byte(packet), from) })
		}
	}()
	return conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

func TestProbeCountsDuplicatesAndRejectedReplies(t *testing.T) {
	requests := make(chan string, 1)
	destination := ssdpServer(t, func(request string, _ netip.AddrPort, reply func(string)) {
		requests <- request
		for _, packet := range []string{response("http://127.0.0.1/d.xml"), "invalid", response("http://127.0.0.1/d.xml")} {
			reply(packet)
		}
	})
	report, err := probe(t.Context(), "ssdp:all", loopback, destination, 200*time.Millisecond, func(string, netip.Addr) {})
	if want := (probeReport{sent: 1, received: 3, rejected: 1, duplicates: 1, locations: 1}); err != nil || report != want {
		t.Fatalf("结果 = %+v，错误 = %v", report, err)
	}
	request := <-requests
	for _, part := range []string{"M-SEARCH * HTTP/1.1\r\n", "MAN: \"ssdp:discover\"\r\n", "\r\nMX: ", "ST: ssdp:all\r\n\r\n", fmt.Sprintf("HOST: %s\r\n", destination)} {
		if !strings.Contains(request, part) {
			t.Errorf("请求缺少 %q：%q", part, request)
		}
	}
}

// 有的设备只答复 ssdp:all；某张网卡不可用时，其余网卡的结果仍须及时通知，且同一地址只通知一次。
func TestSearchNotifiesEachLocationOnceBeforeFinishing(t *testing.T) {
	destination := ssdpServer(t, func(request string, _ netip.AddrPort, reply func(string)) {
		if strings.Contains(request, "ST: ssdp:all\r\n") {
			reply(response("http://127.0.0.1/renderer.xml"))
		}
	})
	iface := func(name, addr string) lan.Interface {
		return lan.Interface{Name: name, Prefix: netip.PrefixFrom(netip.MustParseAddr(addr), 24)}
	}
	type notice struct {
		location string
		via      netip.Addr
	}
	notices := make(chan notice, 8)
	finished := make(chan error, 1)
	go func() {
		finished <- search(t.Context(), []lan.Interface{iface("unavailable", "192.0.2.1"), iface("first", "127.0.0.1"), iface("second", "127.0.0.1")},
			destination, 1300*time.Millisecond, func(location string, via netip.Addr) { notices <- notice{location, via} })
	}()
	select {
	case got := <-notices:
		// 带上发出搜索的本机地址，设备列表据此标出是从哪种网络扫到的。
		if got != (notice{"http://127.0.0.1/renderer.xml", loopback}) {
			t.Fatalf("通知 = %+v", got)
		}
	case err := <-finished:
		t.Fatalf("探测结束前没有通知设备地址：%v", err)
	}
	if err := <-finished; err != nil || len(notices) != 0 {
		t.Fatalf("错误 = %v，多余通知 %d 次", err, len(notices))
	}
}

func TestSilentNetworkIsNotAnError(t *testing.T) {
	destination := ssdpServer(t, func(string, netip.AddrPort, func(string)) {})
	report, err := probe(t.Context(), searchTargets[0], loopback, destination, 50*time.Millisecond, func(string, netip.Addr) {})
	if err != nil || report.received != 0 || report.locations != 0 {
		t.Fatalf("结果 = %+v，错误 = %v", report, err)
	}
}

// 关闭搜索面板后不能继续占用网络直到窗口结束。
func TestCancelledSearchReturnsImmediately(t *testing.T) {
	destination := ssdpServer(t, func(string, netip.AddrPort, func(string)) {})
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	started := time.Now()
	err := search(ctx, []lan.Interface{{Name: "lo", Prefix: netip.PrefixFrom(loopback, 8)}}, destination, time.Minute, func(string, netip.Addr) {})
	if err == nil || time.Since(started) > 10*time.Second {
		t.Fatalf("错误 = %v，耗时 %s", err, time.Since(started))
	}
}
