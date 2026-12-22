// Package server 向投屏设备和本机播放器提供媒体的 HTTP 服务。
package server

import (
	"context"
	"errors"
	"math/bits"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"karamas/core/lan"
	"karamas/core/log"
	"karamas/core/media/session"
	"karamas/core/settings"
)

var logger = log.New("DLNA1080")

// Port 默认端口；避开 8080 这类常被占用的端口，被占用时由系统分配。
const Port = 5726

var loopback = netip.AddrFrom4([4]byte{127, 0, 0, 1})

// Server 一次投屏使用的媒体服务，由引擎创建和关闭。
type Server struct {
	// IP 设备访问本机时使用的地址。
	IP       netip.Addr
	Port     int
	Sessions *session.Sessions
	// Settings 决定是否只接受当前设备取流；为 nil 时总是限制。
	Settings *settings.DLNA

	device  netip.Addr
	forward *forwardPeer
	http    *http.Server
}

// Start 为指定设备启动服务，选用与设备最接近的本机地址。
func Start(device netip.Addr, dlna *settings.DLNA) (*Server, error) {
	return start(device, dlna, Port)
}

// StartDiagnostic 为设备测试启动独立服务，端口由系统分配，不影响正在进行的投屏。
func StartDiagnostic(device netip.Addr, dlna *settings.DLNA) (*Server, error) {
	return start(device, dlna, 0)
}

// StartLocal 为本机播放启动服务，只监听回环地址，端口由系统分配。
func StartLocal() (*Server, error) {
	listener, err := net.Listen("tcp4", netip.AddrPortFrom(loopback, 0).String())
	if err != nil {
		return nil, err
	}
	return serve(listener, &Server{IP: loopback, device: loopback}), nil
}

func start(device netip.Addr, dlna *settings.DLNA, port int) (*Server, error) {
	device = device.Unmap()
	if !device.Is4() {
		return nil, errors.New("媒体服务需要设备的 IPv4 地址")
	}
	interfaces, err := lan.Interfaces()
	if err != nil {
		logger.Warnf("枚举网卡失败：错误=%v", err)
	}
	// 先绑定到设备所在局域网，避免 Android 进程默认走移动数据时，入站连接的回包也被路由到移动网络。
	config := net.ListenConfig{Control: lan.Control(device)}
	listen := func(port int) (net.Listener, error) {
		return config.Listen(context.Background(), "tcp4", ":"+strconv.Itoa(port))
	}
	listener, err := listen(port)
	if err != nil && port != 0 {
		logger.Warnf("端口 %d 不可用，由系统分配：%v", port, err)
		listener, err = listen(0)
	}
	if err != nil {
		return nil, err
	}
	return serve(listener, &Server{
		IP:       nearestAddress(interfaces, device),
		Settings: dlna,
		device:   device,
		forward:  newForwardPeer(interfaces, device),
	}), nil
}

func serve(listener net.Listener, s *Server) *Server {
	s.Port = listener.Addr().(*net.TCPAddr).Port
	s.Sessions = session.New()
	// 不限制读写总时长，避免截断长视频。
	s.http = &http.Server{Handler: s, IdleTimeout: 30 * time.Second, ReadHeaderTimeout: 30 * time.Second}
	logger.Infof("媒体服务器监听地址: %s", listener.Addr())
	go s.http.Serve(listener)
	return s
}

// nearestAddress 选择与目标前缀相同位数最多的本机 IPv4 地址，位数相同时不选回环地址。
func nearestAddress(interfaces []lan.Interface, target netip.Addr) netip.Addr {
	best, most := loopback, -1
	for _, i := range interfaces {
		addr := i.Prefix.Addr()
		if !addr.Is4() {
			continue
		}
		n := bits.LeadingZeros32(ipv4(addr) ^ ipv4(target))
		if n > most || n == most && best.IsLoopback() {
			best, most = addr, n
		}
	}
	return best
}

func ipv4(a netip.Addr) uint32 {
	b := a.As4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

// URL 返回设备可访问的完整地址，resource 不含令牌。
func (s *Server) URL(resource string) string {
	return "http://" + netip.AddrPortFrom(s.IP, uint16(s.Port)).String() + "/" + s.Sessions.ProxyPath(resource)
}

// Close 取消当前会话并停止服务，正在进行的响应随之中断。
func (s *Server) Close() {
	s.Sessions.Clear()
	s.http.Close()
	logger.Infof("媒体服务器已停止")
}
