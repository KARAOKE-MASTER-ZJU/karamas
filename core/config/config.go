// Package config 保存核心各处共用的网络超时。
package config

import "time"

const (
	// SOAPTimeout DLNA SOAP 请求超时。
	SOAPTimeout = 3 * time.Second
	// APITimeout B 站 API 请求超时。
	APITimeout = 3 * time.Second
	// APIIdleTimeout B 站 API 连接的最长空闲时间，空闲更久的连接可能已被网络悄悄断开。
	APIIdleTimeout = 60 * time.Second
	// PlaylistConnectTimeout 点歌台建连超时。
	PlaylistConnectTimeout = 5 * time.Second
	// PlaylistTimeout 点歌台单次请求总超时，包含建连和读取响应体。
	PlaylistTimeout = 8 * time.Second
	// PlaylistIdleTimeout 长于默认的 30 秒心跳间隔，方便下次同步歌单时复用连接。
	PlaylistIdleTimeout = 60 * time.Second
	// ProxyConnectTimeout 媒体上游建连超时。
	ProxyConnectTimeout = 10 * time.Second
)

// Version 应用版本，由宿主启动时写入，用于点歌台请求的 User-Agent。
var Version = "dev"
