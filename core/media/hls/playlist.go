package hls

import (
	"net/url"
	"time"

	"karamas/core/model"
)

// MaxPlaylistBytes 单个清单的大小上限。
const MaxPlaylistBytes = 2 << 20

// Segment 点播清单中的一个分片。
type Segment struct {
	URL   *url.URL
	Start time.Duration
}

// VOD 已选定档位的点播清单。
type VOD struct {
	URL      *url.URL
	Text     string
	Referer  string
	Quality  model.Quality
	Duration time.Duration
	// Segments 可以直接拼接成一个 TS 的分片；加密、分段映射或时间轴不连续时为 nil。
	Segments []Segment
	// FirstTS 用于识别能否调整声音偏移的首个明文 TS 分片。
	FirstTS *url.URL
}

// Variant 主清单中的一档。
type Variant struct {
	URI       string
	Quality   model.Quality
	Height    int
	Bandwidth int64
	// Separate 有独立音轨、字幕或会话密钥，播放器还需要主清单里的关联信息。
	Separate bool
	// Master Separate 时只保留该档的主清单，由 SelectVariant 填写。
	Master string
}

// IsVOD 报告媒体清单是否为完整点播。
func IsVOD(text string) bool { panic("未移植") }

// Variants 解析主清单的档位，同一档只保留码率最高的；没有档位时返回空。
func Variants(text string) ([]Variant, error) { panic("未移植") }

// SelectVariant 选取最接近目标清晰度的一档；不是主清单时返回 nil。
func SelectVariant(text string, preferred model.Quality) (*Variant, error) { panic("未移植") }

// ParseVOD 解析点播媒体清单，按实际分片计算时间轴。
func ParseVOD(u *url.URL, text, referer string, quality model.Quality) (*VOD, error) {
	panic("未移植")
}
