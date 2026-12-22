// Package bilibili 访问 B 站接口：视频信息、清晰度、取源、扫码登录和投屏设备。
// 投屏控制在 core/cast/bilibili。
package bilibili

import (
	"context"

	"karamas/core/media/hls"
	"karamas/core/model"
)

// Session 登录会话，持久化由宿主负责。
type Session struct {
	AccessToken string `json:"access_token"`
	MID         uint64 `json:"mid"`
	ExpiresAt   *int64 `json:"expires_at"`
}

// SetSession 更新取源使用的登录会话，退出登录时传 nil。
func SetSession(s *Session) { panic("未移植") }

// CurrentSession 返回当前登录会话，未登录时为 nil。
func CurrentSession() *Session { panic("未移植") }

// Expired 报告会话是否过期。
func (s *Session) Expired() bool { panic("未移植") }

// Video 一个普通 BV 视频的分 P，Page 从 0 开始。
type Video struct {
	BVID string
	Page int
}

// ParseVideo 解析 BV 号、网页地址、bilibili://video/ 地址和带分 P 的内部格式（BVxxx-page0）。
func ParseVideo(input string) (Video, error) { panic("未移植") }

// String 返回播放状态和歌曲比较统一使用的内部格式 BVxxx-page0。
func (v Video) String() string { panic("未移植") }

// Part 公开的分 P 信息，PageIndex 从 0 开始，Page 用于展示。
type Part struct {
	PageIndex int    `json:"pageIndex"`
	Page      int    `json:"page"`
	CID       uint64 `json:"cid"`
	Part      string `json:"part"`
	Duration  int    `json:"durationSecs"`
}

// Parts 获取视频的全部分 P。
func Parts(ctx context.Context, bvid string) ([]Part, error) { panic("未移植") }

// Cover 返回视频封面的 HTTPS 地址。
func Cover(ctx context.Context, song string) (string, error) { panic("未移植") }

// Quality 小电视投屏可选的一档。
type Quality struct {
	QN    uint32 `json:"qn"`
	Label string `json:"label"`
}

// Qualities 查询小电视投屏可选的清晰度。
func Qualities(ctx context.Context, song string) ([]Quality, error) { panic("未移植") }

// MediaQualities 查询 DLNA 和本机播放可用的清晰度与取源方式。
func MediaQualities(ctx context.Context, song string) ([]model.MediaQuality, error) {
	panic("未移植")
}

// Media 取源结果。URL 非空时为完整 MP4，否则为 DASH 分轨。
type Media struct {
	Choice             model.Choice
	URL                string
	VideoURL, AudioURL string
	// Tracks 生成 HLS 清单所需的信息；接口未提供分段信息时为 nil。
	Tracks *hls.Tracks
}

// ResolveMedia 在 allowed 范围内取源；返回的 Choice 可能与 preferred 不同。
func ResolveMedia(ctx context.Context, video Video, preferred model.Choice, allowed []model.Format) (*Media, error) {
	panic("未移植")
}

// Login 扫码登录。取得二维码后调用一次 onQR；ctx 取消时停止轮询。
func Login(ctx context.Context, buvid string, onQR func(url string)) (*Session, error) {
	panic("未移植")
}
