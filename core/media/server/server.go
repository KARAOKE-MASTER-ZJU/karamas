// Package server 向投屏设备和本机播放器提供媒体的 HTTP 服务。
package server

import (
	"net/netip"

	"karamas/core/media/session"
	"karamas/core/settings"
)

// Port 默认端口；避开 8080 这类常被占用的端口，被占用时由系统分配。
const Port = 5726

// Server 一次投屏使用的媒体服务，由引擎创建和关闭。
type Server struct {
	// IP 设备访问本机时使用的地址。
	IP       netip.Addr
	Port     int
	Sessions *session.Sessions
	Settings *settings.DLNA
}

// Start 为指定设备启动服务，选用与设备最接近的本机地址。
func Start(device netip.Addr, dlna *settings.DLNA) (*Server, error) { panic("未移植") }

// StartLocal 为本机播放启动服务，只监听回环地址。
func StartLocal() (*Server, error) { panic("未移植") }

// StartDiagnostic 为设备测试启动独立服务，端口由系统分配，不影响正在进行的投屏。
func StartDiagnostic(device netip.Addr) (*Server, error) { panic("未移植") }

// URL 返回设备可访问的完整地址，resource 不含令牌。
func (s *Server) URL(resource string) string { panic("未移植") }

// Close 取消当前会话并停止服务。
func (s *Server) Close() { panic("未移植") }
