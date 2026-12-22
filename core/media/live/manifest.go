package live

import (
	"cmp"
	"encoding/xml"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"karamas/core/model"
	"karamas/core/upstream"
)

const maxSegments = 4096

// segment 时间轴上的一个分片，duration 以轨道的时间基为单位。
type segment struct {
	url      *url.URL
	duration int64
}

// representation 选中的一条轨道。
type representation struct {
	init      *url.URL
	timescale uint32
	height    int64
	bandwidth int64
	codecs    string
	kid       Key
	// segments 按编号连续排列，首个编号为 first。
	first    int64
	segments []segment
}

// last 返回最新分片的编号，没有分片时为 -1。
func (r *representation) last() int64 {
	if len(r.segments) == 0 {
		return -1
	}
	return r.first + int64(len(r.segments)) - 1
}

// continues 报告刷新后的轨道能否沿用原来的初始化段和时间轴。
func (r *representation) continues(old *representation) bool {
	return r.init.String() == old.init.String() && r.kid == old.kid && r.timescale == old.timescale &&
		r.codecs == old.codecs && r.last() >= old.last()
}

// manifest 动态 DASH 清单，tracks 依次为视频和音频。
type manifest struct {
	period    string
	tracks    [2]*representation
	refreshed time.Time
}

type xmlManifest struct {
	XMLName xml.Name
	Type    string      `xml:"type,attr"`
	BaseURL []string    `xml:"BaseURL"`
	Periods []xmlPeriod `xml:"Period"`
}

type xmlPeriod struct {
	ID          string          `xml:"id,attr"`
	BaseURL     []string        `xml:"BaseURL"`
	Adaptations []xmlAdaptation `xml:"AdaptationSet"`
}

type xmlAdaptation struct {
	ContentType     string              `xml:"contentType,attr"`
	MIMEType        string              `xml:"mimeType,attr"`
	Height          string              `xml:"height,attr"`
	BaseURL         []string            `xml:"BaseURL"`
	Protections     []xmlProtection     `xml:"ContentProtection"`
	Template        *xmlTemplate        `xml:"SegmentTemplate"`
	Representations []xmlRepresentation `xml:"Representation"`
}

type xmlProtection struct {
	KID string `xml:"default_KID,attr"`
}

type xmlRepresentation struct {
	ID        string       `xml:"id,attr"`
	Codecs    string       `xml:"codecs,attr"`
	Height    string       `xml:"height,attr"`
	Bandwidth string       `xml:"bandwidth,attr"`
	BaseURL   []string     `xml:"BaseURL"`
	Template  *xmlTemplate `xml:"SegmentTemplate"`
}

type xmlTemplate struct {
	Timescale      string       `xml:"timescale,attr"`
	Initialization string       `xml:"initialization,attr"`
	Media          string       `xml:"media,attr"`
	StartNumber    string       `xml:"startNumber,attr"`
	Timeline       *xmlTimeline `xml:"SegmentTimeline"`
}

type xmlTimeline struct {
	Entries []struct {
		Time     string `xml:"t,attr"`
		Duration string `xml:"d,attr"`
		Repeat   string `xml:"r,attr"`
	} `xml:"S"`
}

// parseManifest 解析使用 SegmentTemplate 和 SegmentTimeline 的动态清单，视频选择最合适的清晰度。
func parseManifest(data []byte, effective *url.URL, quality model.Quality) (*manifest, error) {
	var root xmlManifest
	if err := xml.Unmarshal(data, &root); err != nil {
		return nil, upstream.Invalid("DASH 清单格式无效")
	}
	if root.XMLName.Local != "MPD" || root.Type != "dynamic" {
		return nil, upstream.Invalid("当前房间没有动态直播清单")
	}
	if len(root.Periods) == 0 {
		return nil, upstream.Invalid("DASH 清单没有 Period")
	}
	if len(root.Periods) > 1 {
		return nil, upstream.Invalid("当前不支持多 Period 直播清单")
	}
	period := &root.Periods[0]
	base, err := baseURL(effective, root.BaseURL, period.BaseURL)
	if err != nil {
		return nil, err
	}
	m := &manifest{period: period.ID, refreshed: time.Now()}
	for i, kind := range []string{"video", "audio"} {
		if m.tracks[i], err = period.track(base, kind, quality); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// baseURL 依次应用各层的首个 BaseURL。
func baseURL(base *url.URL, levels ...[]string) (*url.URL, error) {
	for _, values := range levels {
		if len(values) == 0 || values[0] == "" {
			continue
		}
		var err error
		if base, err = upstream.ResolveURL(base, strings.TrimSpace(values[0])); err != nil {
			return nil, err
		}
	}
	return base, nil
}

func number(value string, fallback int64) (int64, error) {
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.ParseUint(value, 10, 63)
	if err != nil {
		return 0, upstream.Invalid("DASH 数值字段无效")
	}
	return int64(n), nil
}

func (p *xmlPeriod) track(base *url.URL, kind string, quality model.Quality) (*representation, error) {
	i := slices.IndexFunc(p.Adaptations, func(a xmlAdaptation) bool {
		return a.ContentType == kind || strings.HasPrefix(a.MIMEType, kind)
	})
	if i < 0 {
		return nil, upstream.Invalid("DASH 清单缺少音频或视频轨道")
	}
	adaptation := &p.Adaptations[i]
	selected := adaptation.choose(kind, int64(quality.TargetHeight()))
	if selected == nil {
		return nil, upstream.Invalid("当前只支持 H.264 和 AAC 直播轨道")
	}
	base, err := baseURL(base, adaptation.BaseURL, selected.BaseURL)
	if err != nil {
		return nil, err
	}
	r := &representation{codecs: selected.Codecs}
	template := cmp.Or(selected.Template, adaptation.Template)
	if template == nil {
		return nil, upstream.Invalid("DASH 清单缺少分片模板")
	}
	if err := template.expand(r, base, selected.ID); err != nil {
		return nil, err
	}
	for _, protection := range adaptation.Protections {
		if protection.KID != "" {
			if r.kid, err = ParseKey(protection.KID); err != nil {
				return nil, err
			}
			break
		}
	}
	if r.height, err = number(cmp.Or(selected.Height, adaptation.Height), 0); err != nil {
		return nil, err
	}
	if r.bandwidth, err = number(selected.Bandwidth, 0); err != nil {
		return nil, err
	}
	if kind == "video" && r.height == 0 || r.bandwidth == 0 {
		return nil, upstream.Invalid("DASH 轨道缺少分辨率或带宽描述")
	}
	return r, nil
}

// choose 优先选择不超过目标且最接近的高度，高度相同时选码率最低的一条。
func (a *xmlAdaptation) choose(kind string, target int64) *xmlRepresentation {
	var best *xmlRepresentation
	var bestRank [3]int64
	for i := range a.Representations {
		r := &a.Representations[i]
		if kind == "video" && !strings.HasPrefix(r.Codecs, "avc1") || kind == "audio" && r.Codecs != "mp4a.40.2" {
			continue
		}
		height, _ := strconv.ParseInt(cmp.Or(r.Height, a.Height), 10, 32)
		bandwidth, _ := strconv.ParseInt(r.Bandwidth, 10, 64)
		rank := [3]int64{0, target - height, bandwidth}
		if height > target {
			rank[0], rank[1] = 1, height-target
		}
		if best == nil || slices.Compare(rank[:], bestRank[:]) < 0 {
			best, bestRank = r, rank
		}
	}
	return best
}

// expand 按模板和时间轴生成初始化段和各分片的地址。
func (t *xmlTemplate) expand(r *representation, base *url.URL, id string) error {
	scale, err := number(t.Timescale, 1)
	if err != nil {
		return err
	}
	switch {
	case scale == 0:
		return upstream.Invalid("DASH 时间基不能为零")
	case scale > math.MaxUint32:
		return upstream.Invalid("DASH 时间基过大")
	case id == "":
		return upstream.Invalid("DASH 轨道没有编号")
	case t.Initialization == "":
		return upstream.Invalid("DASH 轨道没有初始化地址")
	case t.Media == "":
		return upstream.Invalid("DASH 轨道没有分片地址")
	case t.Timeline == nil:
		return upstream.Invalid("DASH 清单缺少分片时间轴")
	}
	r.timescale = uint32(scale)
	resolve := func(kind, pattern string, variables ...string) (*url.URL, error) {
		name := strings.NewReplacer(append(variables, "$RepresentationID$", id)...).Replace(pattern)
		if strings.Contains(name, "$") {
			return nil, upstream.Invalid("不支持的 DASH %s模板", kind)
		}
		return upstream.ResolveURL(base, name)
	}
	if r.init, err = resolve("初始化段", t.Initialization); err != nil {
		return err
	}
	if r.first, err = number(t.StartNumber, 1); err != nil {
		return err
	}
	var start int64
	for _, entry := range t.Timeline.Entries {
		duration, err1 := number(entry.Duration, 0)
		repeat, err2 := number(entry.Repeat, 0)
		if start, err = number(entry.Time, start); cmp.Or(err, err1, err2) != nil {
			return cmp.Or(err, err1, err2)
		}
		if duration == 0 || repeat > maxSegments || len(r.segments)+int(repeat)+1 > maxSegments {
			return upstream.Invalid("DASH 分片时间轴无效或过长")
		}
		// r 是额外重复的次数，因此共有 r + 1 个分片。
		for range repeat + 1 {
			u, err := resolve("分片", t.Media, "$Number$", strconv.FormatInt(r.first+int64(len(r.segments)), 10), "$Time$", strconv.FormatInt(start, 10))
			if err != nil {
				return err
			}
			r.segments = append(r.segments, segment{u, duration})
			start += duration
		}
	}
	return nil
}
