package dlna

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"karamas/core/lan"
	"karamas/core/log"
)

var ssdpLog = log.New("DLNA_SSDP")

// 只答复其中一种目标的设备并不少见，三种都搜。
var searchTargets = []string{
	"urn:schemas-upnp-org:service:AVTransport:1",
	"urn:schemas-upnp-org:device:MediaRenderer:1",
	"ssdp:all",
}

var ssdpGroup = netip.MustParseAddrPort("239.255.255.250:1900")

const (
	searchWindow = 5 * time.Second
	// 接收端可能每隔 20 秒才发送一批公告，监听时间要比主动搜索长。
	announceWindow = 25 * time.Second
	// 超出后不再逐条记录收到的数据包。
	detailLimit = 50
)

// onLocation 收到新的描述地址时调用；via 是收到回应的本机地址，公告分不出网卡，为零值。
type onLocation func(location string, via netip.Addr)

// searchInterfaces 选出能发组播的 IPv4 网卡地址。
func searchInterfaces(all []lan.Interface) []lan.Interface {
	const required = net.FlagUp | net.FlagRunning | net.FlagMulticast
	type key struct {
		name string
		addr netip.Addr
	}
	seen := make(map[key]bool)
	var out []lan.Interface
	for _, i := range all {
		addr := i.Prefix.Addr()
		if !addr.Is4() {
			continue
		}
		if i.Flags&required != required || i.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 ||
			addr.IsLoopback() || addr.IsUnspecified() || addr.IsMulticast() || addr == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
			ssdpLog.Debugf("跳过网卡：接口=%s，IPv4=%s，标志=%s", i.Name, addr, i.Flags)
			continue
		}
		if k := (key{i.Name, addr}); !seen[k] {
			seen[k] = true
			out = append(out, i)
		}
	}
	return out
}

// discoverLocations 在所有可用网卡上主动搜索并监听上线公告，同一个描述地址只通知一次。
func discoverLocations(ctx context.Context, notify onLocation) error {
	all, err := lan.Interfaces()
	if err != nil {
		ssdpLog.Errorf("枚举网卡失败：错误=%v", err)
		return err
	}
	return search(ctx, searchInterfaces(all), ssdpGroup, searchWindow, notify)
}

func search(ctx context.Context, interfaces []lan.Interface, destination netip.AddrPort, window time.Duration, notify onLocation) error {
	if len(interfaces) == 0 {
		ssdpLog.Warnf("没有可用于SSDP搜索的IPv4网卡")
		return errors.New("没有已启用且支持组播的 IPv4 网卡")
	}
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		seen     = make(map[string]bool)
		failed   int
		firstErr error
	)
	// 同一地址从几张网卡收到时，记最先收到的那张。
	unique := func(location string, via netip.Addr) {
		mu.Lock()
		known := seen[location]
		seen[location] = true
		mu.Unlock()
		if !known {
			notify(location, via)
		}
	}
	if destination.Addr().IsMulticast() {
		wg.Go(func() {
			// 1900 端口不可用时，仍保留主动搜索的结果。
			if err := listenAnnouncements(ctx, interfaces, destination, unique); err != nil {
				ssdpLog.Warnf("监听 SSDP 公告失败：%v", err)
			}
		})
	}
	for _, i := range interfaces {
		local := i.Prefix.Addr()
		ssdpLog.Infof("搜索网卡：接口=%s，IPv4=%s，显式指定组播出口，目标数=%d", i.Name, local, len(searchTargets))
		for _, target := range searchTargets {
			wg.Go(func() {
				if _, err := probe(ctx, target, local, destination, window, unique); err != nil {
					ssdpLog.Errorf("目标探测失败：接口=%s，IPv4=%s，目标=%s，错误=%v", i.Name, local, target, err)
					mu.Lock()
					failed++
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
				}
			})
		}
	}
	wg.Wait()
	ssdpLog.Infof("SSDP探测结束：网卡地址数=%d，失败探测=%d，合并后描述地址=%d", len(interfaces), failed, len(seen))
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if len(seen) == 0 {
		return firstErr
	}
	return nil
}

type probeReport struct {
	sent, received, rejected, duplicates, errors, locations int
}

func openProbe(ctx context.Context, local netip.Addr) (*net.UDPConn, error) {
	config := net.ListenConfig{Control: func(network, address string, c syscall.RawConn) error {
		if err := lan.Control(local)(network, address, c); err != nil {
			return err
		}
		return configure(c, func(s socketHandle) error {
			// 绑定源地址之外，还需明确指定组播出口，避免组播沿默认路由发出。
			if err := syscall.SetsockoptInet4Addr(s, syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, local.As4()); err != nil {
				return os.NewSyscallError("setsockopt", err)
			}
			return os.NewSyscallError("setsockopt", syscall.SetsockoptInt(s, syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, 2))
		})
	}}
	conn, err := config.ListenPacket(ctx, "udp4", netip.AddrPortFrom(local, 0).String())
	if err != nil {
		return nil, err
	}
	return conn.(*net.UDPConn), nil
}

func configure(c syscall.RawConn, f func(socketHandle) error) error {
	var optErr error
	if err := c.Control(func(fd uintptr) { optErr = f(socketHandle(fd)) }); err != nil {
		return err
	}
	return optErr
}

// probe 向一种目标发出搜索，1 秒后重发一次，在 window 内接收回应。
func probe(ctx context.Context, target string, local netip.Addr, destination netip.AddrPort, window time.Duration, notify onLocation) (probeReport, error) {
	var report probeReport
	conn, err := openProbe(ctx, local)
	if err != nil {
		return report, err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()

	request := fmt.Appendf(nil, "M-SEARCH * HTTP/1.1\r\nHOST: %s\r\nMAN: \"ssdp:discover\"\r\nMX: 3\r\nST: %s\r\n\r\n", destination, target)
	started := time.Now()
	source := conn.LocalAddr()
	ssdpLog.Infof("探测开始：目标=%s，本地=%s，目的=%s，MX=3，TTL=2，窗口=%dms", target, source, destination, window.Milliseconds())
	send := func() error {
		n, err := conn.WriteToUDPAddrPort(request, destination)
		if err != nil {
			return err
		}
		report.sent++
		ssdpLog.Debugf("UDP已发送：目标=%s，本地=%s，目的=%s，字节=%d，序号=%d", target, source, destination, n, report.sent)
		return nil
	}
	if err := send(); err != nil {
		ssdpLog.Errorf("UDP发送失败：目标=%s，本地=%s，错误=%v", target, source, err)
		return report, err
	}
	var lastErr error
	locations := make(map[string]bool)
	receive := func(until time.Time) (more bool) {
		conn.SetReadDeadline(until)
		buffer := make([]byte, 65535)
		for {
			n, from, err := conn.ReadFromUDPAddrPort(buffer)
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return true
			}
			if err != nil {
				if ctx.Err() == nil {
					report.errors++
					lastErr = err
					ssdpLog.Errorf("UDP接收失败：目标=%s，错误=%v", target, err)
				}
				return false
			}
			report.received++
			detailed := report.received <= detailLimit
			if report.received == detailLimit+1 {
				ssdpLog.Debugf("目标=%s：后续数据包省略逐条日志，继续统计和处理", target)
			}
			r, err := parseReply(buffer[:n])
			if err != nil {
				report.rejected++
				if detailed {
					ssdpLog.Warnf("UDP收到但无法使用：请求目标=%s，来源=%s，字节=%d，原因=%v", target, from, n, err)
				}
				continue
			}
			if detailed {
				ssdpLog.Debugf("UDP收到响应：请求目标=%s，来源=%s，字节=%d，ST=%s，USN=%s，LOCATION=%s", target, from, n, logField(r.st), logField(r.usn), endpoint(r.location))
			}
			if locations[r.location] {
				report.duplicates++
				continue
			}
			locations[r.location] = true
			notify(r.location, local)
		}
	}
	deadline := started.Add(window)
	if retryAt := started.Add(time.Second); retryAt.Before(deadline) {
		if receive(retryAt) {
			if err := send(); err != nil {
				report.errors++
				lastErr = err
				ssdpLog.Errorf("UDP重发失败：目标=%s，错误=%v", target, err)
			}
			receive(deadline)
		}
	} else {
		receive(deadline)
	}
	report.locations = len(locations)
	ssdpLog.Infof("目标探测结果：目标=%s，本地=%s，发送=%d，UDP收到=%d，响应拒绝=%d，重复=%d，描述地址=%d，收发错误=%d，耗时=%dms",
		target, source, report.sent, report.received, report.rejected, report.duplicates, report.locations, report.errors, time.Since(started).Milliseconds())
	// 没有可用结果时保留收发错误，供宿主区分网络失败与空列表。
	if report.locations == 0 {
		return report, lastErr
	}
	return report, nil
}

// listenAnnouncements 用一个 socket 监听所有网卡上的上线公告。
func listenAnnouncements(ctx context.Context, interfaces []lan.Interface, group netip.AddrPort, notify onLocation) error {
	config := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		return configure(c, func(s socketHandle) error {
			for _, option := range reuseOptions {
				if err := syscall.SetsockoptInt(s, syscall.SOL_SOCKET, option, 1); err != nil {
					return os.NewSyscallError("setsockopt", err)
				}
			}
			return nil
		})
	}}
	packet, err := config.ListenPacket(ctx, "udp4", netip.AddrPortFrom(netip.IPv4Unspecified(), group.Port()).String())
	if err != nil {
		return err
	}
	conn := packet.(*net.UDPConn)
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if err := joinGroup(conn, interfaces, group.Addr()); err != nil {
		return err
	}
	conn.SetReadDeadline(time.Now().Add(announceWindow))
	ssdpLog.Infof("开始监听 SSDP 公告：组播=%s，窗口=%d秒", group, int(announceWindow.Seconds()))
	seen := make(map[string]bool)
	buffer := make([]byte, 65535)
	for {
		n, from, err := conn.ReadFromUDPAddrPort(buffer)
		if errors.Is(err, os.ErrDeadlineExceeded) || ctx.Err() != nil {
			ssdpLog.Infof("SSDP 公告监听结束：描述地址=%d", len(seen))
			return nil
		}
		if err != nil {
			return err
		}
		if location, ok := parseAnnouncement(buffer[:n]); ok && !seen[location] {
			seen[location] = true
			ssdpLog.Infof("收到 SSDP 上线公告：来源=%s，描述地址=%s", from, endpoint(location))
			notify(location, netip.Addr{})
		}
	}
}

// joinGroup 在每个网卡地址上加入组播，至少成功一个即可监听。
func joinGroup(conn *net.UDPConn, interfaces []lan.Interface, group netip.Addr) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	attempted := make(map[netip.Addr]bool)
	joined := false
	var firstErr error
	for _, i := range interfaces {
		local := i.Prefix.Addr()
		if attempted[local] {
			continue
		}
		attempted[local] = true
		err := configure(raw, func(s socketHandle) error {
			return syscall.SetsockoptIPMreq(s, syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, &syscall.IPMreq{Multiaddr: group.As4(), Interface: local.As4()})
		})
		if err == nil {
			joined = true
			continue
		}
		ssdpLog.Warnf("无法监听组播公告：接口=%s，IPv4=%s，错误=%v", i.Name, local, err)
		if firstErr == nil {
			firstErr = err
		}
	}
	if joined {
		return nil
	}
	return firstErr
}

type reply struct{ location, st, usn string }

// headerLines 逐行读取头部字段，遇到空行结束；缺少冒号时返回错误。
func headerLines(lines []string, field func(key, value string) error) error {
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			return nil
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return errors.New("响应头缺少冒号")
		}
		if err := field(strings.ToLower(strings.TrimSpace(key)), strings.TrimSpace(value)); err != nil {
			return err
		}
	}
	return nil
}

func parseReply(data []byte) (reply, error) {
	r := reply{st: "<未提供>", usn: "<未提供>"}
	if !utf8.Valid(data) {
		return r, errors.New("响应不是UTF-8")
	}
	lines := strings.Split(string(data), "\n")
	status := strings.Fields(lines[0])
	if len(status) < 2 || status[0] != "HTTP/1.1" && status[0] != "HTTP/1.0" || status[1] != "200" {
		return r, errors.New("不是HTTP 200 SSDP响应")
	}
	found := false
	err := headerLines(lines[1:], func(key, value string) error {
		switch key {
		case "location":
			if found {
				return errors.New("重复LOCATION响应头")
			}
			found, r.location = true, value
		case "st":
			r.st = value
		case "usn":
			r.usn = value
		}
		return nil
	})
	if err != nil {
		return r, err
	}
	return r, checkLocation(r.location)
}

// parseAnnouncement 只接受投屏设备的上线公告，离线公告和其他 UPnP 设备不触发描述请求。
func parseAnnouncement(data []byte) (location string, ok bool) {
	if !utf8.Valid(data) {
		return "", false
	}
	lines := strings.Split(string(data), "\n")
	if request := strings.Fields(lines[0]); strings.Join(request, " ") != "NOTIFY * HTTP/1.1" {
		return "", false
	}
	fields := make(map[string]string)
	err := headerLines(lines[1:], func(key, value string) error {
		if key == "location" || key == "nt" || key == "nts" {
			if _, repeated := fields[key]; repeated {
				return errors.New("重复的公告字段")
			}
			fields[key] = value
		}
		return nil
	})
	if err != nil || !strings.EqualFold(fields["nts"], "ssdp:alive") {
		return "", false
	}
	nt := fields["nt"]
	i := strings.LastIndexByte(nt, ':')
	if i < 0 || nt[:i] != "urn:schemas-upnp-org:device:MediaRenderer" && nt[:i] != "urn:schemas-upnp-org:service:AVTransport" {
		return "", false
	}
	if version, err := strconv.ParseUint(nt[i+1:], 10, 32); err != nil || version == 0 {
		return "", false
	}
	return fields["location"], checkLocation(fields["location"]) == nil
}

func checkLocation(location string) error {
	if location == "" {
		return errors.New("缺少LOCATION响应头")
	}
	u, err := url.Parse(location)
	if err != nil {
		return errors.New("LOCATION不是有效URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" {
		return errors.New("LOCATION不是HTTP(S)设备描述地址")
	}
	return nil
}

// endpoint 返回写入日志的描述地址：保留主机、端口和路径，去掉账号、查询参数和片段。
func endpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<无效描述地址>"
	}
	u.User, u.RawQuery, u.Fragment, u.RawFragment = nil, "", "", ""
	return u.String()
}

// logField 去掉外部内容中的控制字符并截断到 200 个字符。
func logField(value string) string {
	out := make([]rune, 0, 200)
	for _, r := range value {
		if len(out) == cap(out) {
			break
		}
		if !unicode.IsControl(r) {
			out = append(out, r)
		}
	}
	return string(out)
}
