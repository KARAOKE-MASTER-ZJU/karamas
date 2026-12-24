// Package upstream 负责读取媒体上游：共用的 HTTP 客户端、来源请求头、严格的 Range 读取和限长下载。
package upstream

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"karamas/core/config"
	"karamas/core/lan"
)

// Client 媒体请求共用的客户端。只限制建连时间，单次请求的期限由 ctx 决定，避免截断长视频。
// 重定向时保留请求自带的 Referer、User-Agent 和 Range。
var Client = &http.Client{Transport: NewTransport(config.ProxyConnectTimeout, 90*time.Second)}

// NewTransport 创建设置了建连期限和空闲期限的 Transport。
func NewTransport(connect, idle time.Duration) *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second, Control: lan.InternetControl}).DialContext,
		TLSHandshakeTimeout:   connect,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       idle,
		ExpectContinueTimeout: time.Second,
	}
}

// HTTP1Only 关闭 HTTP/2。HTTP/2 超时只取消当前流，后续请求仍会复用失效的连接；HTTP/1.1 超时即丢弃连接。
func HTTP1Only(t *http.Transport) *http.Transport {
	t.ForceAttemptHTTP2 = false
	t.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	return t
}

const (
	// VisionOSUserAgent 与解析 YouTube 时使用的客户端一致，通用 UA 只能读到开头，后续 Range 会失败。
	VisionOSUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 15_7_3) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.0 Safari/605.1.15"
	defaultUserAgent  = "Mozilla/5.0"
	youtubeReferer    = "https://www.youtube.com/"
	bilibiliReferer   = "https://www.bilibili.com/"
)

// Referer 返回 B 站或 YouTube 媒体地址的来源页。B 站 CDN 域名不固定，googlevideo.com 以外都视为 B 站，其他网站的媒体须用 Origin。
func Referer(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil {
		if host := strings.ToLower(u.Hostname()); host == "googlevideo.com" || strings.HasSuffix(host, ".googlevideo.com") {
			return youtubeReferer
		}
	}
	return bilibiliReferer
}

// UserAgent 按媒体地址所属站点返回请求标识。
func UserAgent(rawURL string) string {
	if Referer(rawURL) == youtubeReferer {
		return VisionOSUserAgent
	}
	return defaultUserAgent
}

// StripURL 去掉请求错误里的地址，避免签名参数进入日志或界面。
func StripURL(err error) error {
	if e, ok := errors.AsType[*url.Error](err); ok {
		return e.Err
	}
	return err
}

// IsTimeout 报告错误是否由超时引起。
func IsTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	e, ok := errors.AsType[net.Error](err)
	return ok && e.Timeout()
}
