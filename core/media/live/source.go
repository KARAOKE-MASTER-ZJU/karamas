// Package live 代理直播 HLS，并把动态 DASH 转成 fMP4 HLS。
package live

import "net/url"

// Key 16 字节的 KID 或 AES-128 密钥。
type Key [16]byte

// Source 从页面或响应识别出的直播源。
type Source struct {
	// Manifest HLS 主清单或 DASH 的 MPD 地址。
	Manifest *url.URL
	DASH     bool
	// Keys 按 KID 查找密钥，音视频可以不同；只保留在会话内存中。
	Keys    map[Key]Key
	Referer string
}
