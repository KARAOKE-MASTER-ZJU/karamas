// Package sources 识别歌曲地址并取得可播放的媒体源。
package sources

import (
	"context"
	"net/url"

	"karamas/core/media/hls"
	"karamas/core/media/live"
	"karamas/core/model"
)

// Qualities 查询可提供的档位，只读取页面、播放元数据和 HLS 清单，不下载媒体。
func Qualities(ctx context.Context, song string) ([]model.MediaQuality, error) { panic("未移植") }

// SupportsSplitTracks 报告是否为音视频分轨的站点；这类源在设备直连时仍可由本机生成 HLS 清单。
func SupportsSplitTracks(song string) bool { panic("未移植") }

// IsYouTube 报告是否为 YouTube 视频地址。
func IsYouTube(song string) bool { panic("未移植") }

// YouTubeMedia YouTube 的分轨取源结果。
type YouTubeMedia struct {
	Quality            model.Quality
	VideoURL, AudioURL string
	Duration           int
	Tracks             *hls.Tracks
}

// ResolveYouTube 取得不高于 maxHeight 的分轨。
func ResolveYouTube(ctx context.Context, song string, maxHeight int) (*YouTubeMedia, error) {
	panic("未移植")
}

// IsAcFun 报告是否为 A 站地址。已识别的 A 站网页即使格式有误，也返回 true，避免被当作媒体直链。
func IsAcFun(song string) bool { panic("未移植") }

// ResolveAcFun 取得 A 站视频指定分 P 的点播清单。
func ResolveAcFun(ctx context.Context, song string, quality model.Quality) (*hls.VOD, error) {
	panic("未移植")
}

// HTTPMedia 按响应内容识别出的通用链接，只有一个字段组有值。
type HTTPMedia struct {
	// URL 可直接播放的原始地址，Container 说明其封装。
	URL       *url.URL
	Container Container
	// Size FLV 文件大小，未知时为 0。
	Size int64
	Live *live.Source
	VOD  *hls.VOD
}

// Container 通用链接的封装格式。
type Container string

const (
	Native Container = "native"
	MP4    Container = "mp4"
	FLV    Container = "flv"
	TS     Container = "ts"
)

// ResolveHTTP 识别通用 HTTP 链接，不依赖扩展名判断直播和清单。
func ResolveHTTP(ctx context.Context, song string, quality model.Quality) (*HTTPMedia, error) {
	panic("未移植")
}

// ResolveLive 识别直播网页；不是直播页时返回 nil。明确标明格式的媒体直链不会发起请求。
func ResolveLive(ctx context.Context, song string) (*live.Source, error) { panic("未移植") }

// DirectMedia 设备直连时使用的地址。
type DirectMedia struct {
	URL    string
	Choice model.Choice
	// Duration 未知时为 0。
	Duration int
	Live     bool
}

// ResolveDirect 取得设备可以自行读取的地址，覆盖通用链接、A 站、B 站和 YouTube。
// mode 不允许可用格式时返回带设置提示的错误。
func ResolveDirect(ctx context.Context, song string, preferred model.Choice, mode model.Mode) (*DirectMedia, error) {
	panic("未移植")
}
