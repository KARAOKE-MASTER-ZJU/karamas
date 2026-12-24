package sources

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"karamas/core/log"
	"karamas/core/media/hls"
	"karamas/core/model"
	"karamas/core/upstream"
)

const (
	youtubeOrigin   = "https://www.youtube.com"
	youtubeTimeout  = 30 * time.Second
	maxYouTubeReply = 8 << 20

	// VISIONOS 客户端直接返回不需要解签名的地址。IOS 等客户端的地址没有 PO 证明时只能读到开头，
	// 因此这个客户端失败时直接报错，不换用其他客户端。
	youtubeClientID      = "101"
	youtubeClientVersion = "1.02"

	// 约两成访客只能读取媒体开头，抽中时换访客重取。
	visitorAttempts = 3
)

var (
	errYouTubeTimeout = errors.New("YouTube 取源超时")
	errRestricted     = errors.New("YouTube 只允许读取视频开头，请稍后重试")

	logger = log.New("YOUTUBE")
	// lastVisitor 上次取源成功的访客，留给下一次使用。
	lastVisitor atomic.Pointer[visitor]
)

// parseHTTP 解析 HTTP(S) 地址，返回小写的主机名；其他地址返回 nil。
func parseHTTP(raw string) (u *url.URL, host string) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" {
		return nil, ""
	}
	return u, strings.ToLower(u.Hostname())
}

// IsYouTube 报告是否为 YouTube 视频地址。
func IsYouTube(song string) bool {
	switch _, host := parseHTTP(song); host {
	case "youtube.com", "www.youtube.com", "m.youtube.com", "music.youtube.com", "youtu.be", "www.youtu.be":
		return true
	}
	return false
}

// youtubeID 提取视频 ID，不是视频页时为空。
func youtubeID(song string) string {
	u, host := parseHTTP(song)
	if u == nil || !IsYouTube(song) {
		return ""
	}
	var id string
	switch kind, rest, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/"); {
	case strings.HasSuffix(host, "youtu.be"):
		id = strings.TrimPrefix(u.Path, "/")
	case u.Path == "/watch":
		id = u.Query().Get("v")
	case kind == "shorts" || kind == "live" || kind == "embed":
		id, _, _ = strings.Cut(rest, "/")
	}
	if len(id) != 11 || strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
		return ""
	}
	return id
}

// YouTubeMedia YouTube 的分轨取源结果。
type YouTubeMedia struct {
	Quality            model.Quality
	VideoURL, AudioURL string
	Duration           int
	Tracks             *hls.Tracks
}

type youtubeFormat struct {
	Itag       int           `json:"itag"`
	URL        string        `json:"url"`
	MIME       string        `json:"mimeType"`
	Bitrate    int64         `json:"bitrate"`
	Height     int           `json:"height"`
	InitRange  *youtubeRange `json:"initRange"`
	IndexRange *youtubeRange `json:"indexRange"`
	Size       int64         `json:"contentLength,string"`
	DRM        []string      `json:"drmFamilies"`
	// Compressed 压缩过动态范围的版本，与原版并列提供。
	Compressed bool `json:"isDrc"`
	// AudioTrack 只有多音轨视频才有。
	AudioTrack struct {
		Default bool `json:"audioIsDefault"`
	} `json:"audioTrack"`
}

type youtubeRange struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

func (r *youtubeRange) String() string { return r.Start + "-" + r.End }

// usable 报告轨道能否用于播放：编码匹配、带分段索引、不受 DRM 保护。
func (f *youtubeFormat) usable(mime string) bool {
	return strings.HasPrefix(f.MIME, mime) && f.InitRange != nil && f.IndexRange != nil && len(f.DRM) == 0
}

func (f *youtubeFormat) track() *hls.Track {
	_, codecs, _ := strings.Cut(f.MIME, `codecs="`)
	track, _ := hls.NewTrack(f.URL, strings.TrimSuffix(codecs, `"`), f.Bitrate, f.InitRange.String(), f.IndexRange.String())
	return track
}

// checkTail 试读最后一个字节，确认访客能读到媒体末尾。
// 只识别被拒绝的情况，其他错误留给播放时处理，那里有重试。
func (f *youtubeFormat) checkTail(ctx context.Context) error {
	if f.Size == 0 {
		return nil
	}
	_, err := upstream.FetchRange(ctx, f.URL, upstream.Range{Start: f.Size - 1, End: f.Size}, f.Size, upstream.Referer(f.URL))
	if status, ok := errors.AsType[*upstream.StatusError](err); ok && status.Code == http.StatusForbidden {
		return errRestricted
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err != nil {
		logger.Warnf("试读音轨末尾失败：%v", err)
	}
	return nil
}

// original 报告音轨是否为视频原声。轨道名称随界面语言变化，地址里的标记不变。
func (f *youtubeFormat) original() bool {
	u, err := url.Parse(f.URL)
	return err == nil && slices.Contains(strings.Split(u.Query().Get("xtags"), ":"), "acont=original")
}

// compareAudio 依次比较原声、默认音轨、是否压缩过动态范围和码率，配音的码率可能高于原声。
func compareAudio(a, b *youtubeFormat) int {
	prefer := func(a, b bool) int {
		switch {
		case a == b:
			return 0
		case a:
			return 1
		}
		return -1
	}
	return cmp.Or(
		prefer(a.original(), b.original()),
		prefer(a.AudioTrack.Default, b.AudioTrack.Default),
		prefer(!a.Compressed, !b.Compressed),
		cmp.Compare(a.Bitrate, b.Bitrate),
	)
}

// chooseFormats 选取不高于 maxHeight 的 H.264 视频轨和最合适的 AAC 音频轨。
func chooseFormats(formats []youtubeFormat, maxHeight int) (video, audio *youtubeFormat, err error) {
	for i := range formats {
		f := &formats[i]
		switch {
		case f.usable(`video/mp4; codecs="avc1.`) && f.Height > 0 && f.Height <= maxHeight:
			if video == nil || cmp.Or(cmp.Compare(f.Height, video.Height), cmp.Compare(f.Bitrate, video.Bitrate)) > 0 {
				video = f
			}
		case f.usable(`audio/mp4; codecs="mp4a.`):
			if audio == nil || compareAudio(f, audio) > 0 {
				audio = f
			}
		}
	}
	switch {
	case video == nil:
		return nil, nil, errors.New("YouTube 没有可用的 H.264 视频轨")
	case audio == nil:
		return nil, nil, errors.New("YouTube 没有可用的 AAC 音频轨")
	case video.URL == "" || audio.URL == "":
		return nil, nil, errors.New("YouTube 返回的地址需要解签名，暂不支持")
	}
	return video, audio, nil
}

type youtubeReply struct {
	Playability struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	} `json:"playabilityStatus"`
	Details struct {
		Seconds string `json:"lengthSeconds"`
	} `json:"videoDetails"`
	Streaming *struct {
		Formats []youtubeFormat `json:"adaptiveFormats"`
	} `json:"streamingData"`
}

// ResolveYouTube 取得不高于 maxHeight 的分轨。
func ResolveYouTube(ctx context.Context, song string, maxHeight int) (*YouTubeMedia, error) {
	id := youtubeID(song)
	if id == "" {
		return nil, errors.New("不是有效的 YouTube 视频链接")
	}
	ctx, cancel := context.WithTimeoutCause(ctx, youtubeTimeout, errYouTubeTimeout)
	defer cancel()
	for attempt := 1; ; attempt++ {
		media, err := resolveOnce(ctx, id, maxHeight)
		switch {
		case context.Cause(ctx) == errYouTubeTimeout:
			return nil, errYouTubeTimeout
		case err != errRestricted || attempt == visitorAttempts:
			return media, err
		}
		logger.Warnf("访客受限，只能读取媒体开头，换访客重取（%d/%d）：video=%s", attempt, visitorAttempts-1, id)
	}
}

// resolveOnce 用一个访客取源，访客受限时返回 errRestricted。
func resolveOnce(ctx context.Context, id string, maxHeight int) (*YouTubeMedia, error) {
	// 先取走，成功后再放回，失败的访客不会留给下一次。
	v := lastVisitor.Swap(nil)
	if v == nil {
		var err error
		if v, err = newVisitor(ctx); err != nil {
			return nil, fmt.Errorf("连接 YouTube 失败：%w", err)
		}
	}
	reply, err := v.player(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("查询 YouTube 视频失败：%w", err)
	}
	if reply.Playability.Status != "OK" || reply.Streaming == nil {
		return nil, fmt.Errorf("YouTube 视频无法播放：%s（%s）", cmp.Or(reply.Playability.Reason, "没有说明原因"), reply.Playability.Status)
	}
	video, audio, err := chooseFormats(reply.Streaming.Formats, maxHeight)
	if err != nil {
		return nil, err
	}
	if err := audio.checkTail(ctx); err != nil {
		return nil, err
	}
	lastVisitor.Store(v)
	media := &YouTubeMedia{Quality: model.P720, VideoURL: video.URL, AudioURL: audio.URL}
	if video.Height > 720 {
		media.Quality = model.P1080
	}
	media.Duration, _ = strconv.Atoi(reply.Details.Seconds)
	if v, a := video.track(), audio.track(); v != nil && a != nil {
		media.Tracks = &hls.Tracks{Video: v, Audio: a}
	}
	return media, nil
}

// visitor YouTube 分配的匿名访客标识和地区，没有它时请求会被当作机器人拒绝。
type visitor struct{ id, language, region string }

func newVisitor(ctx context.Context) (*visitor, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, youtubeOrigin+"/sw.js_data", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Referer", youtubeOrigin+"/sw.js")
	req.Header.Set("Accept-Language", "en-US")
	body, err := readYouTube(req)
	if err != nil {
		return nil, err
	}
	var data any
	if err := json.Unmarshal(bytes.TrimPrefix(body, []byte(")]}'")), &data); err != nil {
		return nil, fmt.Errorf("解析访客标识失败：%w", err)
	}
	// 位置固定的嵌套数组：[0][2][0][0] 是设备信息，其中 0 为语言、1 为地区、13 为访客标识。
	for _, i := range []int{0, 2, 0, 0} {
		data = element(data, i)
	}
	text := func(i int, fallback string) string {
		s, _ := element(data, i).(string)
		return cmp.Or(s, fallback)
	}
	v := &visitor{id: text(13, ""), language: text(0, "en"), region: text(1, "US")}
	if v.id == "" {
		return nil, errors.New("响应中没有访客标识")
	}
	return v, nil
}

func element(value any, index int) any {
	if items, _ := value.([]any); index < len(items) {
		return items[index]
	}
	return nil
}

func (v *visitor) player(ctx context.Context, id string) (*youtubeReply, error) {
	body, err := json.Marshal(map[string]any{
		"videoId": id, "contentCheckOk": true, "racyCheckOk": true,
		"context": map[string]any{"client": map[string]any{
			"clientName": "VISIONOS", "clientVersion": youtubeClientVersion,
			"deviceMake": "Apple", "deviceModel": "RealityDevice17,1",
			"osName": "visionOS", "osVersion": "26.5.23O471", "platform": "MOBILE",
			"userAgent": upstream.VisionOSUserAgent, "visitorData": v.id, "hl": v.language, "gl": v.region,
		}},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, youtubeOrigin+"/youtubei/v1/player?prettyPrint=false&alt=json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", youtubeOrigin)
	req.Header.Set("X-Goog-Visitor-Id", v.id)
	req.Header.Set("X-Youtube-Client-Name", youtubeClientID)
	req.Header.Set("X-Youtube-Client-Version", youtubeClientVersion)
	data, err := readYouTube(req)
	if err != nil {
		return nil, err
	}
	reply := new(youtubeReply)
	if err := json.Unmarshal(data, reply); err != nil {
		return nil, fmt.Errorf("解析视频信息失败：%w", err)
	}
	return reply, nil
}

func readYouTube(req *http.Request) ([]byte, error) {
	req.Header.Set("User-Agent", upstream.VisionOSUserAgent)
	resp, err := upstream.Client.Do(req)
	if err != nil {
		return nil, upstream.StripURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, &upstream.StatusError{Action: "请求被拒绝", Code: resp.StatusCode}
	}
	return upstream.ReadBody(resp.Body, maxYouTubeReply)
}
