package sources

import (
	"cmp"
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"karamas/core/media/hls"
	"karamas/core/model"
	"karamas/core/upstream"
)

const acfunReferer = "https://www.acfun.cn/"

// acfunVideo A 站视频的一个分 P，part 从 1 开始。
type acfunVideo struct {
	url  *url.URL
	part int
}

var errAcFunURL = upstream.Invalid("请使用 A 站视频链接，例如 https://www.acfun.cn/v/ac4621380")

// parseAcFun 解析 A 站视频链接；不是 A 站地址时返回 nil，是 A 站但不是视频页时报错。
func parseAcFun(song string) (*acfunVideo, error) {
	u, err := url.Parse(song)
	if err != nil {
		return nil, nil
	}
	if host := strings.ToLower(u.Hostname()); host != "www.acfun.cn" && host != "acfun.cn" {
		return nil, nil
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	id, ok := strings.CutPrefix(path, "/v/ac")
	if !ok || u.Scheme != "http" && u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return nil, errAcFunURL
	}
	id, number, ok := strings.Cut(id, "_")
	if !ok {
		number = "1"
	}
	aid, err1 := strconv.ParseUint(id, 10, 64)
	part, err2 := strconv.ParseUint(number, 10, 31)
	if err1 != nil || err2 != nil || aid == 0 || part == 0 {
		return nil, errAcFunURL
	}
	return &acfunVideo{&url.URL{Scheme: "https", Host: "www.acfun.cn", Path: path}, int(part)}, nil
}

// IsAcFun 报告是否为 A 站地址。已识别的 A 站网页即使格式有误，也返回 true，避免被当作媒体直链。
func IsAcFun(song string) bool {
	video, err := parseAcFun(song)
	return video != nil || err != nil
}

var acfunQualities = map[string]model.Quality{
	"1080p60": model.P1080P60,
	"1080p+":  model.P1080H,
	"1080p":   model.P1080,
	"720p60":  model.P720P60,
	"720p":    model.P720,
	"540p":    model.P480,
	"360p":    model.P360,
}

// acfunStream 一档清晰度和它的清单地址，主地址在前。
type acfunStream struct {
	quality model.Quality
	label   string
	urls    []*url.URL
}

type acfunInfo struct {
	VideoList []struct {
		ID json.RawMessage `json:"id"`
	} `json:"videoList"`
	Current struct {
		ID       json.RawMessage `json:"id"`
		Playback string          `json:"ksPlayJson"`
	} `json:"currentVideoInfo"`
}

type acfunPlayback struct {
	AdaptationSet []struct {
		Representation []struct {
			QualityType  string   `json:"qualityType"`
			QualityLabel string   `json:"qualityLabel"`
			URL          string   `json:"url"`
			BackupURL    []string `json:"backupUrl"`
		} `json:"representation"`
	} `json:"adaptationSet"`
}

func acfunPageInfo(html string) (*acfunInfo, error) {
	_, rest, _ := strings.Cut(html, "window.videoInfo")
	for part := range strings.SplitSeq(rest, "window.videoInfo") {
		text, ok := strings.CutPrefix(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		// 只读赋值后的第一个 JSON 对象，由解析器处理嵌套括号、引号和转义。
		info := new(acfunInfo)
		if json.NewDecoder(strings.NewReader(text)).Decode(info) == nil {
			return info, nil
		}
	}
	return nil, upstream.Invalid("A 站页面缺少有效的视频信息")
}

func (v *acfunVideo) parsePage(html string) ([]acfunStream, error) {
	info, err := acfunPageInfo(html)
	if err != nil {
		return nil, err
	}
	if len(info.VideoList) > 0 {
		// 列表里的 id 是字符串，当前视频的 id 是数字。
		text := func(id json.RawMessage) string { return strings.Trim(string(id), `"`) }
		mismatched := func(want, got string) bool { return want != "" && got != "" && want != got }
		if v.part > len(info.VideoList) || mismatched(text(info.VideoList[v.part-1].ID), text(info.Current.ID)) {
			return nil, upstream.Invalid("A 站视频没有返回指定的分 P")
		}
	}
	if info.Current.Playback == "" {
		return nil, upstream.Invalid("A 站视频缺少播放信息")
	}
	var playback acfunPlayback
	if err := json.Unmarshal([]byte(info.Current.Playback), &playback); err != nil {
		return nil, upstream.Invalid("A 站视频播放信息无效")
	}
	var streams []acfunStream
	if len(playback.AdaptationSet) > 0 {
		for _, item := range playback.AdaptationSet[0].Representation {
			quality, ok := acfunQualities[item.QualityType]
			if !ok {
				continue
			}
			stream := acfunStream{quality: quality, label: item.QualityLabel}
			if strings.TrimSpace(stream.label) == "" {
				stream.label = item.QualityType
			}
			for _, address := range append([]string{item.URL}, item.BackupURL...) {
				if u, err := upstream.ResolveURL(v.url, address); err == nil && address != "" {
					stream.urls = append(stream.urls, u)
				}
			}
			if len(stream.urls) > 0 {
				streams = append(streams, stream)
			}
		}
	}
	if len(streams) == 0 {
		return nil, upstream.Invalid("A 站视频没有可用的 HLS 地址")
	}
	return streams, nil
}

func (v *acfunVideo) streams(ctx context.Context) ([]acfunStream, error) {
	_, body, err := upstream.Fetch(ctx, v.url, acfunReferer, maxPageBytes)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(body) {
		return nil, upstream.Invalid("A 站页面不是 UTF-8")
	}
	return v.parsePage(string(body))
}

func (v *acfunVideo) qualities(ctx context.Context) ([]model.MediaQuality, error) {
	streams, err := v.streams(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]model.MediaQuality, len(streams))
	for i, s := range streams {
		items[i] = vodQuality(s.quality, s.label, true)
	}
	return items, nil
}

// chooseStream 选取最接近目标的一档，距离相同时选较低的。
func chooseStream(streams []acfunStream, preferred model.Quality) acfunStream {
	distance := func(q model.Quality) int { return max(int(q)-int(preferred), int(preferred)-int(q)) }
	return slices.MinFunc(streams, func(a, b acfunStream) int {
		return cmp.Or(cmp.Compare(distance(a.quality), distance(b.quality)), cmp.Compare(a.quality, b.quality))
	})
}

// ResolveAcFun 取得 A 站视频指定分 P 的点播清单。
func ResolveAcFun(ctx context.Context, song string, quality model.Quality) (*hls.VOD, error) {
	video, err := parseAcFun(song)
	if err != nil {
		return nil, err
	}
	if video == nil {
		return nil, errAcFunURL
	}
	return video.resolve(ctx, quality)
}

// resolve 依次尝试选定档位的主地址和备用地址。
func (v *acfunVideo) resolve(ctx context.Context, preferred model.Quality) (*hls.VOD, error) {
	streams, err := v.streams(ctx)
	if err != nil {
		return nil, err
	}
	stream := chooseStream(streams, preferred)
	for _, u := range stream.urls {
		var vod *hls.VOD
		if vod, err = stream.fetch(ctx, u); err == nil {
			return vod, nil
		}
	}
	return nil, err
}

func (s acfunStream) fetch(ctx context.Context, u *url.URL) (*hls.VOD, error) {
	list, err := fetchPlaylist(ctx, u, acfunReferer)
	if err != nil {
		return nil, err
	}
	media, err := list.resolve(ctx, s.quality)
	if err != nil {
		return nil, err
	}
	if media.VOD == nil {
		return nil, upstream.Invalid("A 站没有返回完整的 HLS 点播清单")
	}
	return media.VOD, nil
}
