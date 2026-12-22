package playlist

import (
	"net/http"
	"runtime"

	"karamas/core/config"
	"karamas/core/upstream"
)

// client 访问点歌台。单次请求的期限由 ctx 决定；空闲连接保留到下次心跳，方便复用。
// 点歌台在本机时不经过代理，由 http.ProxyFromEnvironment 保证。WebSocket 也要求 HTTP/1.1。
var client = &http.Client{
	Transport: upstream.HTTP1Only(upstream.NewTransport(config.PlaylistConnectTimeout, config.PlaylistIdleTimeout)),
}

// UserAgent 点歌台请求使用的客户端标识，例如 karamas/0.8.0 (android)。
func UserAgent() string {
	platform := runtime.GOOS
	if platform == "darwin" {
		platform = "macos"
	}
	return "karamas/" + config.Version + " (" + platform + ")"
}

// Do 以应用身份请求点歌台。
func Do(r *http.Request) (*http.Response, error) {
	r.Header.Set("User-Agent", UserAgent())
	return client.Do(r)
}
