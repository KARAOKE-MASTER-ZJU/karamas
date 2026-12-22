package bilibili

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"karamas/core/media/hls"
	"karamas/core/model"
)

// playURL 播放接口的响应。DASH 和单文件 MP4 使用同一结构，只有一种有值。
type playURL struct {
	Format            string   `json:"format"`
	Quality           uint32   `json:"quality"`
	AcceptQuality     []uint32 `json:"accept_quality"`
	AcceptDescription []string `json:"accept_description"`
	SupportFormats    []struct {
		Quality        uint32 `json:"quality"`
		Format         string `json:"format"`
		NewDescription string `json:"new_description"`
		Description    string `json:"description"`
		DisplayDesc    string `json:"display_desc"`
	} `json:"support_formats"`
	Files []track `json:"durl"`
	DASH  struct {
		Video []track `json:"video"`
		Audio []track `json:"audio"`
	} `json:"dash"`
}

// track 一条 DASH 轨道或一个 MP4 文件。接口对同一字段可能使用驼峰或下划线命名。
type track struct {
	ID        uint32 `json:"id"`
	CodecID   uint32 `json:"codecid"`
	Codecs    string `json:"codecs"`
	Bandwidth int64  `json:"bandwidth"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`

	BaseURL    string   `json:"baseUrl"`
	BaseURL2   string   `json:"base_url"`
	URL        string   `json:"url"`
	BackupURL  []string `json:"backupUrl"`
	BackupURL2 []string `json:"backup_url"`

	Segment  *segmentBase `json:"SegmentBase"`
	Segment2 *segmentBase `json:"segment_base"`
}

type segmentBase struct {
	Initialization string `json:"initialization"`
	Index          string `json:"indexRange"`
	Index2         string `json:"index_range"`
}

// requestPlayURL 查询播放地址；已登录时签名请求，否则按游客查询。
func requestPlayURL(ctx context.Context, bvid string, cid uint64, params url.Values) (*playURL, error) {
	params.Set("bvid", bvid)
	params.Set("cid", strconv.FormatUint(cid, 10))
	var query string
	if s := playbackSession(); s != nil {
		// try_look 是游客试看高清的参数，登录后不需要。
		params.Del("try_look")
		params.Set("access_key", s.AccessToken)
		params.Set("appkey", AppKey)
		params.Set("ts", timestamp())
		query = sign(params)
	} else {
		query = Encode(params)
	}
	data := new(playURL)
	if err := get(ctx, "/x/player/playurl", query, referer+"video/"+bvid, data); err != nil {
		return nil, fmt.Errorf("获取播放信息失败：%w", err)
	}
	return data, nil
}

func requestDASH(ctx context.Context, bvid string, cid uint64, qn model.Quality) (*playURL, error) {
	return requestPlayURL(ctx, bvid, cid, url.Values{
		"qn": {qnString(qn)}, "fnval": {"4048"}, "fnver": {"0"}, "fourk": {"1"}, "try_look": {"1"},
	})
}

func requestMP4(ctx context.Context, bvid string, cid uint64, qn model.Quality) (*playURL, error) {
	return requestPlayURL(ctx, bvid, cid, url.Values{
		"qn": {qnString(qn)}, "type": {""}, "otype": {"json"}, "platform": {"html5"}, "high_quality": {"1"},
	})
}

func qnString(q model.Quality) string { return strconv.FormatUint(uint64(q), 10) }

// Quality 小电视投屏可选的一档。
type Quality struct {
	QN    uint32 `json:"qn"`
	Label string `json:"label"`
}

// Qualities 查询小电视投屏可选的清晰度。
func Qualities(ctx context.Context, song string) ([]Quality, error) {
	video, err := ParseVideo(song)
	if err != nil {
		return nil, err
	}
	part, err := video.Part(ctx)
	if err != nil {
		return nil, err
	}
	query := url.Values{
		"bvid": {video.BVID}, "cid": {strconv.FormatUint(part.CID, 10)},
		"qn": {"80"}, "fnval": {"4048"}, "fourk": {"1"},
	}
	data := new(playURL)
	if err := get(ctx, "/x/player/playurl", Encode(query), referer+"video/"+video.BVID, data); err != nil {
		return nil, fmt.Errorf("获取清晰度失败：%w", err)
	}
	return data.qualities()
}

// qualities 返回接口声明的档位，只保留投屏控制支持的，避免选中后被拒绝。
func (p *playURL) qualities() ([]Quality, error) {
	if p.AcceptQuality == nil {
		return nil, errors.New("B站未返回清晰度列表")
	}
	var items []Quality
	for i, qn := range p.AcceptQuality {
		quality, ok := model.QualityFromQN(qn)
		if !ok || containsQN(items, qn) {
			continue
		}
		var label string
		for _, f := range p.SupportFormats {
			if f.Quality == qn {
				label = firstText(f.NewDescription, f.Description, f.DisplayDesc)
				break
			}
		}
		if label == "" && i < len(p.AcceptDescription) {
			label = firstText(p.AcceptDescription[i])
		}
		items = append(items, Quality{qn, cmp.Or(label, quality.Label())})
	}
	if len(items) == 0 {
		return nil, errors.New("该分 P 没有可用的投屏清晰度")
	}
	return items, nil
}

func containsQN(items []Quality, qn uint32) bool {
	return slices.ContainsFunc(items, func(q Quality) bool { return q.QN == qn })
}

func firstText(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// mp4File 返回单文件 MP4；登录后的 HTML5 接口也可能返回 FLV 或分段文件。
func (p *playURL) mp4File() (*track, error) {
	if !strings.HasPrefix(p.Format, "mp4") || len(p.Files) != 1 || len(p.Files[0].urls()) == 0 {
		return nil, errors.New("B站未返回单文件 MP4")
	}
	return &p.Files[0], nil
}

// mp4Qualities 返回可以取得单文件 MP4 的档位，排除列表里的 FLV 档位。
func (p *playURL) mp4Qualities() ([]Quality, error) {
	if _, err := p.mp4File(); err != nil {
		return nil, err
	}
	items, err := p.qualities()
	return slices.DeleteFunc(items, func(q Quality) bool {
		for _, f := range p.SupportFormats {
			if f.Quality == q.QN && f.Format != "" {
				return !strings.HasPrefix(f.Format, "mp4")
			}
		}
		return false
	}), err
}

// tracks 选取指定档位的视频轨和码率最高的音频轨。
func (p *playURL) tracks(qn uint32) (video, audio *track, err error) {
	if video = bestTrack(p.DASH.Video, func(t *track) bool { return t.ID == qn }); video == nil {
		return nil, nil, fmt.Errorf("B站未返回 %s 的 DASH 视频轨", model.Quality(qn).Label())
	}
	if audio = bestTrack(p.DASH.Audio, func(*track) bool { return true }); audio == nil {
		return nil, nil, errors.New("B站未返回有效的 DASH 音频轨")
	}
	return video, audio, nil
}

// bestTrack 在带有地址的轨道中优先选 H.264，兼容本地播放器和更多 DLNA 设备，其次比较码率。
func bestTrack(tracks []track, match func(*track) bool) *track {
	var best *track
	for i := range tracks {
		t := &tracks[i]
		if !match(t) || len(t.urls()) == 0 {
			continue
		}
		if best == nil || t.h264() && !best.h264() || t.h264() == best.h264() && t.Bandwidth > best.Bandwidth {
			best = t
		}
	}
	return best
}

func (t *track) h264() bool { return strings.HasPrefix(t.Codecs, "avc1") }

// urls 返回去重后的媒体地址，主地址在前。
func (t *track) urls() []string {
	var urls []string
	for _, raw := range slices.Concat([]string{t.BaseURL, t.BaseURL2, t.URL}, t.BackupURL, t.BackupURL2) {
		u, err := url.Parse(raw)
		if err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && !slices.Contains(urls, raw) {
			urls = append(urls, raw)
		}
	}
	return urls
}

// hls 返回生成 HLS 清单所需的轨道，primary 排在最前；接口没有给出分段信息时返回 nil。
func (t *track) hls(primary string) *hls.Track {
	segment := cmp.Or(t.Segment, t.Segment2)
	if segment == nil {
		return nil
	}
	result, ok := hls.NewTrack(primary, t.Codecs, t.Bandwidth, segment.Initialization, cmp.Or(segment.Index, segment.Index2))
	if !ok {
		return nil
	}
	for _, u := range t.urls() {
		if u != primary && !strings.ContainsAny(u, "\r\n\"") {
			result.URLs = append(result.URLs, u)
		}
	}
	return result
}

// hlsTracks 返回一对 HLS 轨道，任意一条缺少分段信息时为 nil。
func hlsTracks(video, audio *track, videoURL, audioURL string) *hls.Tracks {
	v, a := video.hls(videoURL), audio.hls(audioURL)
	if v == nil || a == nil {
		return nil
	}
	return &hls.Tracks{Video: v, Audio: a}
}

// mergeQualities 合并 DASH 和 MP4 两次查询的档位；其中一次失败时传 nil。
func mergeQualities(dash, mp4 *playURL) ([]model.MediaQuality, error) {
	candidates, err := cmp.Or(dash, mp4).qualities()
	if err != nil {
		return nil, err
	}
	advertised := len(candidates)
	if dash != nil {
		// 部分响应的 accept_quality 会漏掉实际返回的轨道，以轨道为准补齐。
		for _, t := range dash.DASH.Video {
			if q, ok := model.QualityFromQN(t.ID); ok {
				candidates = append(candidates, Quality{t.ID, q.Label()})
			}
		}
	}
	var direct []Quality
	if mp4 != nil {
		if direct, err = mp4.mp4Qualities(); err != nil {
			logger.Debugf("MP4 清晰度未确认：%v", err)
		}
		candidates = append(candidates, direct...)
	}

	items := make([]model.MediaQuality, 0, len(candidates))
	for i, c := range candidates {
		if slices.ContainsFunc(items, func(q model.MediaQuality) bool { return q.QN == c.QN }) {
			continue
		}
		formats := []model.Format{}
		if containsQN(direct, c.QN) {
			formats = append(formats, model.MP4)
		}
		if dash != nil {
			if video, audio, err := dash.tracks(c.QN); err == nil {
				formats = append(formats, model.DASH)
				if hlsTracks(video, audio, video.urls()[0], audio.urls()[0]) != nil {
					formats = append(formats, model.HLS)
				}
			}
		}
		if i < advertised || len(formats) > 0 {
			items = append(items, model.MediaQuality{QN: c.QN, Label: c.Label, Formats: formats})
		}
	}
	return items, nil
}
