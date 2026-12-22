// Package live 代理直播 HLS，并把动态 DASH 转成 fMP4 HLS。
package live

import (
	"context"
	"encoding/hex"
	"net/url"
	"strings"

	"karamas/core/media/hls"
	"karamas/core/media/mp4"
	"karamas/core/model"
	"karamas/core/upstream"
)

// Key 16 字节的 KID 或 AES-128 密钥。
type Key = mp4.Key

// ParseKey 解析 32 位十六进制的 KID 或密钥，可以带 UUID 形式的连字符。
func ParseKey(text string) (key Key, err error) {
	data, err := hex.DecodeString(strings.ReplaceAll(text, "-", ""))
	if err != nil || len(data) != len(key) {
		return key, upstream.Invalid("直播密钥格式无效")
	}
	return Key(data), nil
}

// Source 从页面或响应识别出的直播源。
type Source struct {
	// Manifest HLS 主清单或 DASH 的 MPD 地址。
	Manifest *url.URL
	DASH     bool
	// Keys 按 KID 查找密钥，音视频可以不同；只保留在会话内存中。
	Keys    map[Key]Key
	Referer string
}

// resources 按名称提供清单和分片。
type resources interface {
	// Resource 返回清单引用的内容，已滚出直播窗口时返回 hls.ErrExpired。
	Resource(ctx context.Context, name string) (*hls.Resource, error)
}

// Media 准备好的直播。
type Media struct {
	resources
	// Quality 实际选用的清晰度。
	Quality model.Quality
	// AudioDelay 声音偏移已生效；HLS 直播原样转发，不能调整。
	AudioDelay bool
}

// Prepare 读取直播清单并确认可以播放。
func Prepare(ctx context.Context, source *Source, quality model.Quality, audioDelay int) (*Media, error) {
	if !source.DASH {
		proxy, err := hls.NewLiveProxy(ctx, source.Manifest, source.Referer)
		if err != nil {
			return nil, err
		}
		return &Media{resources: proxy, Quality: quality}, nil
	}
	d, err := newDASH(ctx, source, quality, audioDelay)
	if err != nil {
		return nil, err
	}
	return &Media{resources: d, Quality: d.quality(), AudioDelay: true}, nil
}
