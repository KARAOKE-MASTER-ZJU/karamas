// Package model 定义清晰度、取源方式和选档规则，不依赖其他核心包。
package model

import (
	"cmp"
	"slices"
)

// Quality 媒体清晰度，数值沿用 B 站 /x/tv/stream/cmd 接口的协议常量（qn）；Original 表示无分档的原始地址。
type Quality uint32

const (
	Original Quality = 0
	P240     Quality = 6
	P360     Quality = 16
	P480     Quality = 32
	P720     Quality = 64
	P720P60  Quality = 74
	P1080    Quality = 80
	P1080H   Quality = 112
	P1080P60 Quality = 116
	P4K      Quality = 120
	HDR      Quality = 125
	Dolby    Quality = 126
	P8K      Quality = 127
)

// Qualities 全部可选档位，从低到高排列，不含 Original。
var Qualities = []Quality{P240, P360, P480, P720, P720P60, P1080, P1080H, P1080P60, P4K, HDR, Dolby, P8K}

var labels = map[Quality]string{
	Original: "原始",
	P240:     "240P 极速",
	P360:     "360P 流畅",
	P480:     "480P 标清",
	P720:     "720P 准高清",
	P720P60:  "720P60 高帧率",
	P1080:    "1080P 高清",
	P1080H:   "1080P 高码率",
	P1080P60: "1080P60 高帧率",
	P4K:      "4K 超清",
	HDR:      "HDR 真彩",
	Dolby:    "杜比视界",
	P8K:      "8K 超高清",
}

// QualityFromQN 校验 qn 是否为支持的档位。
func QualityFromQN(qn uint32) (Quality, bool) {
	q := Quality(qn)
	return q, slices.Contains(Qualities, q)
}

// Label 返回展示名称。
func (q Quality) Label() string { return labels[q] }

// TargetHeight 返回选取分轨时的目标高度。
func (q Quality) TargetHeight() int {
	switch q {
	case P240:
		return 240
	case P360:
		return 360
	case P480:
		return 480
	case P720, P720P60:
		return 720
	case P4K, HDR, Dolby:
		return 2160
	case P8K:
		return 4320
	default:
		return 1080
	}
}

// Next 循环到下一档。
func (q Quality) Next() Quality {
	i := max(slices.Index(Qualities, q), 0)
	return Qualities[(i+1)%len(Qualities)]
}

// Format DLNA 和本机播放的取源方式。
type Format string

const (
	MP4  Format = "mp4"
	DASH Format = "dash"
	HLS  Format = "hls"
	TS   Format = "ts"
)

// ParseFormat 校验取源方式名称。
func ParseFormat(s string) (Format, bool) {
	f := Format(s)
	return f, slices.Contains(formatOrder, f)
}

// 同时用于展示和回退的顺序。
var formatOrder = []Format{MP4, DASH, TS, HLS}

// Choice 清晰度和取源方式的一个组合。
type Choice struct {
	Quality Quality
	Format  Format
}

// SelectChoice 从可用组合中选档：原取源方式优先，没有时按 MP4、DASH、TS、HLS 的顺序选择；
// 每种方式都优先选不高于目标的最高档，只有更高档时选其中最低档。
func SelectChoice(preferred Choice, available []Choice) (Choice, bool) {
	if len(available) == 0 {
		return Choice{}, false
	}
	rank := func(c Choice) [3]int {
		mode := 0
		if c.Format != preferred.Format {
			mode = slices.Index(formatOrder, c.Format) + 1
		}
		distance := int(c.Quality) - int(preferred.Quality)
		if distance > 0 {
			return [3]int{mode, 1, distance}
		}
		return [3]int{mode, 0, -distance}
	}
	return slices.MinFunc(available, func(a, b Choice) int {
		ra, rb := rank(a), rank(b)
		return slices.Compare(ra[:], rb[:])
	}), true
}

// OrderFormats 返回 allowed 中的取源方式，preferred 可用时排在最前。
func OrderFormats(preferred Format, allowed []Format) []Format {
	ordered := make([]Format, 0, len(allowed))
	if slices.Contains(allowed, preferred) {
		ordered = append(ordered, preferred)
	}
	for _, f := range allowed {
		if f != preferred {
			ordered = append(ordered, f)
		}
	}
	return ordered
}

// Mode 播放模式，决定允许使用的取源方式。
type Mode struct {
	kind modeKind
	hls  bool
}

type modeKind int

const (
	modeLocal modeKind = iota
	modeProxy
	modeDirect
)

// LocalMode 本机播放。
func LocalMode() Mode { return Mode{kind: modeLocal} }

// ProxyMode 设备经本机反向代理取源。
func ProxyMode(hls bool) Mode { return Mode{modeProxy, hls} }

// DirectMode 设备直连媒体源。
func DirectMode(hls bool) Mode { return Mode{modeDirect, hls} }

// Direct 报告是否由设备直连媒体源。
func (m Mode) Direct() bool { return m.kind == modeDirect }

// Formats 返回该模式允许的取源方式，顺序同时用于展示和回退。
func (m Mode) Formats() []Format {
	switch {
	case m.kind == modeLocal:
		return []Format{MP4, DASH, HLS}
	case m.kind == modeProxy && m.hls:
		return slices.Clone(formatOrder)
	case m.kind == modeProxy:
		return []Format{MP4, DASH, TS}
	case m.hls:
		return []Format{MP4, HLS}
	default:
		return []Format{MP4}
	}
}

// Unavailable 返回没有可用格式时给用户的说明。
func (m Mode) Unavailable() string {
	switch {
	case m.kind == modeDirect && !m.hls:
		return "直连模式没有可用格式，请开启媒体反向代理或「HLS 播放（实验性）」"
	case m.kind == modeDirect:
		return "此视频无法直连，请开启媒体反向代理"
	case m.kind == modeProxy && !m.hls:
		return "此视频没有可用的代理格式，请开启「HLS 播放（实验性）」后重试"
	default:
		return "当前播放模式没有可用的媒体格式"
	}
}

// MediaQuality 媒体源可提供的一档清晰度和对应的取源方式。
type MediaQuality struct {
	QN      uint32   `json:"qn"`
	Label   string   `json:"label"`
	Formats []Format `json:"formats"`
}

// UnavailableError 媒体源有可用档位，但当前播放模式都不支持。
type UnavailableError struct{ Mode Mode }

func (e *UnavailableError) Error() string { return e.Mode.Unavailable() }

// AvailableQualities 按播放模式过滤媒体源的档位，current 是播放端当前的 qn，没有时传 0。
func AvailableQualities(items []MediaQuality, mode Mode, current uint32) ([]MediaQuality, error) {
	options := make([]MediaQuality, 0, len(items))
	for _, item := range items {
		var formats []Format
		for _, f := range mode.Formats() {
			if slices.Contains(item.Formats, f) {
				formats = append(formats, f)
			}
		}
		if len(formats) == 0 {
			continue
		}
		qn := item.QN
		// 单档清单只有格式可切换，沿用播放端的正数 qn，遥控命令不接受 0。
		if qn == 0 && slices.Contains(item.Formats, HLS) {
			qn = cmp.Or(current, uint32(P720))
		}
		options = append(options, MediaQuality{QN: qn, Label: item.Label, Formats: formats})
	}
	if len(options) == 0 && len(items) > 0 {
		return nil, &UnavailableError{mode}
	}
	slices.SortStableFunc(options, func(a, b MediaQuality) int { return cmp.Compare(a.QN, b.QN) })
	return options, nil
}
