package hls

import (
	"cmp"
	"math"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"karamas/core/model"
	"karamas/core/upstream"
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

// Seconds 返回整秒时长，不足一秒按一秒计。
func (v *VOD) Seconds() int { return max(int(v.Duration/time.Second), 1) }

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

	attrs string
}

const (
	tagStreamInf = "#EXT-X-STREAM-INF:"
	tagExtInf    = "#EXTINF:"
)

// IsVOD 报告媒体清单是否为完整点播。
func IsVOD(text string) bool {
	for line := range strings.Lines(text) {
		if strings.TrimSpace(line) == "#EXT-X-ENDLIST" {
			return true
		}
	}
	return false
}

// attribute 读取标签中的一项属性。带引号的值可能含逗号，只用于读取数值类属性。
func attribute(attrs, key string) string {
	for part := range strings.SplitSeq(attrs, ",") {
		if name, value, ok := strings.Cut(strings.TrimSpace(part), "="); ok && name == key {
			return value
		}
	}
	return ""
}

func variantQuality(height int, highFPS bool) model.Quality {
	switch {
	case height <= 0:
		return model.Original
	case height <= 240:
		return model.P240
	case height <= 360:
		return model.P360
	case height <= 540:
		return model.P480
	case height <= 720 && highFPS:
		return model.P720P60
	case height <= 720:
		return model.P720
	case height <= 1080 && highFPS:
		return model.P1080P60
	case height <= 1080:
		return model.P1080
	case height <= 2160:
		return model.P4K
	default:
		return model.P8K
	}
}

// Variants 解析主清单的档位，同一档只保留码率最高的；没有档位时返回空。
func Variants(text string) ([]Variant, error) {
	var variants []Variant
	var attrs string
	pending, separate := false, false
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#EXT-X-MEDIA:") && strings.Contains(line, `URI="`) || strings.HasPrefix(line, "#EXT-X-SESSION-KEY:") {
			separate = true
		}
		if value, ok := strings.CutPrefix(line, tagStreamInf); ok {
			attrs, pending = value, true
			continue
		}
		if !pending || line == "" || line[0] == '#' {
			continue
		}
		pending = false
		_, h, _ := strings.Cut(attribute(attrs, "RESOLUTION"), "x")
		height, _ := strconv.Atoi(h)
		bandwidth, _ := strconv.ParseInt(attribute(attrs, "BANDWIDTH"), 10, 64)
		fps, _ := strconv.ParseFloat(attribute(attrs, "FRAME-RATE"), 32)
		variants = append(variants, Variant{
			URI:       line,
			Quality:   variantQuality(height, fps > 48),
			Height:    height,
			Bandwidth: bandwidth,
			attrs:     attrs,
		})
	}
	if pending {
		return nil, upstream.Invalid("HLS 主清单缺少媒体地址")
	}
	for i := range variants {
		variants[i].Separate = separate
	}
	// 遥控协议用 qn 和格式标识一项，同一档位优先提供码率较高的版本。
	slices.SortStableFunc(variants, func(a, b Variant) int {
		return cmp.Or(cmp.Compare(a.Quality, b.Quality), cmp.Compare(b.Bandwidth, a.Bandwidth))
	})
	return slices.CompactFunc(variants, func(a, b Variant) bool { return a.Quality == b.Quality }), nil
}

// SelectVariant 选取最接近目标清晰度的一档；不是主清单时返回 nil。
func SelectVariant(text string, preferred model.Quality) (*Variant, error) {
	variants, err := Variants(text)
	if err != nil || len(variants) == 0 {
		return nil, err
	}
	target := preferred.TargetHeight()
	rank := func(v Variant) []int64 {
		return []int64{
			penalty(v.Quality != preferred),
			penalty(v.Height == 0),
			penalty(v.Height > target),
			int64(max(v.Height-target, target-v.Height)),
			-v.Bandwidth,
		}
	}
	selected := slices.MinFunc(variants, func(a, b Variant) int { return slices.Compare(rank(a), rank(b)) })
	if selected.Quality == model.Original {
		selected.Quality = preferred
	}
	if selected.Separate {
		selected.Master = singleVariantMaster(text, selected)
	}
	return &selected, nil
}

func penalty(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func singleVariantMaster(text string, v Variant) string {
	var out strings.Builder
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") && !strings.HasPrefix(line, tagStreamInf) {
			out.WriteString(line + "\n")
		}
	}
	out.WriteString(tagStreamInf + v.attrs + "\n" + v.URI + "\n")
	return out.String()
}

// ParseVOD 解析点播媒体清单，按实际分片计算时间轴。
func ParseVOD(u *url.URL, text, referer string, quality model.Quality) (*VOD, error) {
	if !strings.HasPrefix(text, "#EXTM3U") || !IsVOD(text) {
		return nil, upstream.Invalid("没有完整的 HLS 点播清单")
	}
	var segments []Segment
	var total, duration time.Duration
	clearTS, continuous := true, true
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if info, ok := strings.CutPrefix(line, tagExtInf); ok {
			value, _, _ := strings.Cut(info, ",")
			seconds, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil {
				return nil, upstream.Invalid("HLS 分片时长无效")
			}
			d := math.Round(seconds * float64(time.Second))
			// 上一个时长还没有对应的分片时也算无效。
			if !(d >= 1) || d >= math.MaxInt64 || duration != 0 {
				return nil, upstream.Invalid("HLS 分片时长或地址无效")
			}
			duration = time.Duration(d)
			continue
		}
		if line[0] == '#' {
			// 不连续的时间轴仍可逐片改写，但不能直接拼接。
			switch tag, _, _ := strings.Cut(line, ":"); tag {
			case "#EXT-X-KEY", "#EXT-X-MAP", "#EXT-X-BYTERANGE", "#EXT-X-GAP", "#EXT-X-I-FRAMES-ONLY":
				clearTS = false
			case "#EXT-X-DISCONTINUITY":
				continuous = false
			}
			continue
		}
		segment, err := upstream.ResolveURL(u, line)
		if err != nil {
			return nil, err
		}
		if duration == 0 {
			return nil, upstream.Invalid("缺少 HLS 分片时长")
		}
		if ext := path.Ext(segment.EscapedPath()); ext != "" && !strings.EqualFold(ext, ".ts") {
			clearTS = false
		}
		segments = append(segments, Segment{URL: segment, Start: total})
		if total > math.MaxInt64-duration {
			return nil, upstream.Invalid("HLS 时长溢出")
		}
		total += duration
		duration = 0
	}
	if len(segments) == 0 || duration != 0 {
		return nil, upstream.Invalid("HLS 点播清单缺少分片")
	}
	vod := &VOD{URL: u, Text: text, Referer: referer, Quality: quality, Duration: total}
	if clearTS {
		vod.FirstTS = segments[0].URL
		if continuous {
			vod.Segments = segments
		}
	}
	return vod, nil
}
