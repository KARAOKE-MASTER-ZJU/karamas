package sources

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"karamas/core/media/hls"
	"karamas/core/media/live"
	"karamas/core/model"
	"karamas/core/parallel"
	"karamas/core/upstream"
)

const (
	requestTimeout = 20 * time.Second
	maxPageBytes   = 4 << 20
)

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

// originalFormat 返回地址扩展名写明的单文件格式，没有写明时为空。
func originalFormat(song string) model.Format {
	u, err := url.Parse(song)
	if err != nil {
		return ""
	}
	switch strings.ToLower(path.Ext(u.EscapedPath())) {
	case ".mp4", ".m4v":
		return model.MP4
	case ".ts":
		return model.TS
	}
	return ""
}

// playlist 识别出的 HLS 清单，尚未选档。
type playlist struct {
	url     *url.URL
	text    string
	referer string
}

// open 请求页面或媒体，返回响应、去掉参数的内容类型和请求使用的来源页。关闭响应体时结束请求。
func open(ctx context.Context, u *url.URL, userAgent string) (*http.Response, string, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		cancel()
		return nil, "", upstream.Invalid("媒体地址无效")
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Referer", upstream.Origin(u))
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := upstream.Client.Do(req)
	if err != nil {
		cancel()
		return nil, "", upstream.StripURL(err)
	}
	resp.Body = &cancelBody{resp.Body, cancel}
	contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return resp, contentType, nil
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

func isHTML(contentType string) bool {
	return contentType == "text/html" || contentType == "application/xhtml+xml"
}

// probe 按响应内容识别链接，media 和 list 只有一个有值。只读识别所需的数据头，直播和大文件都不等待完整下载。
func probe(ctx context.Context, song string) (media *HTTPMedia, list *playlist, err error) {
	u, err := url.Parse(song)
	if err != nil {
		return nil, nil, upstream.Invalid("媒体地址无效")
	}
	if u, err = upstream.ResolveURL(u, song); err != nil {
		return nil, nil, err
	}
	resp, contentType, err := open(ctx, u, upstream.UserAgent(song))
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, nil, &upstream.StatusError{Action: "读取媒体失败", Code: resp.StatusCode}
	}
	if isHTML(contentType) {
		body, err := upstream.ReadBody(resp.Body, maxPageBytes)
		if err != nil {
			return nil, nil, err
		}
		source, err := parseLivePage(resp.Request.URL, body)
		if err != nil {
			return nil, nil, err
		}
		return &HTTPMedia{Live: source}, nil, nil
	}

	body := bufio.NewReader(resp.Body)
	head, err := body.Peek(9)
	if err == nil && len(upstream.TrimBOM(head)) < len(head) {
		head, err = body.Peek(10)
	}
	if err != nil && err != io.EOF {
		return nil, nil, upstream.StripURL(err)
	}
	switch {
	case bytes.HasPrefix(head, []byte("FLV\x01")):
		return &HTTPMedia{URL: u, Container: FLV, Size: max(resp.ContentLength, 0)}, nil, nil
	case bytes.HasPrefix(upstream.TrimBOM(head), []byte("#EXTM3U")),
		contentType == "application/vnd.apple.mpegurl", contentType == "application/x-mpegurl":
		data, err := upstream.ReadBody(body, hls.MaxPlaylistBytes)
		if err != nil {
			return nil, nil, err
		}
		text, err := playlistText(data)
		return nil, &playlist{resp.Request.URL, text, upstream.Origin(u)}, err
	case len(head) >= 8 && string(head[4:8]) == "ftyp":
		return &HTTPMedia{URL: u, Container: MP4}, nil, nil
	case originalFormat(song) == model.TS:
		return &HTTPMedia{URL: u, Container: TS}, nil, nil
	default:
		return &HTTPMedia{URL: u, Container: Native}, nil, nil
	}
}

func playlistText(data []byte) (string, error) {
	data = upstream.TrimBOM(data)
	if !utf8.Valid(data) {
		return "", upstream.Invalid("HLS 清单不是 UTF-8")
	}
	if !bytes.HasPrefix(data, []byte("#EXTM3U")) {
		return "", upstream.Invalid("媒体源没有返回 HLS 清单")
	}
	return string(data), nil
}

// fetchPlaylist 下载清单，返回的地址是重定向后的。
func fetchPlaylist(ctx context.Context, u *url.URL, referer string) (*playlist, error) {
	effective, data, err := upstream.Fetch(ctx, u, referer, hls.MaxPlaylistBytes)
	if err != nil {
		return nil, err
	}
	text, err := playlistText(data)
	if err != nil {
		return nil, err
	}
	return &playlist{effective, text, referer}, nil
}

// ResolveHTTP 识别通用 HTTP 链接，不依赖扩展名判断直播和清单。
func ResolveHTTP(ctx context.Context, song string, quality model.Quality) (*HTTPMedia, error) {
	media, list, err := probe(ctx, song)
	if err != nil || list == nil {
		return media, err
	}
	return list.resolve(ctx, quality)
}

// resolve 选取最接近 preferred 的一档，并区分直播和点播。
func (p *playlist) resolve(ctx context.Context, preferred model.Quality) (*HTTPMedia, error) {
	variant, err := hls.SelectVariant(p.text, preferred)
	if err != nil {
		return nil, err
	}
	media, quality, master := p, preferred, ""
	if variant != nil {
		u, err := upstream.ResolveURL(p.url, variant.URI)
		if err != nil {
			return nil, err
		}
		if media, err = fetchPlaylist(ctx, u, p.referer); err != nil {
			return nil, err
		}
		quality, master = variant.Quality, variant.Master
	}
	if !hls.IsVOD(media.text) {
		manifest := media.url
		if master != "" {
			manifest = p.url
		}
		return &HTTPMedia{Live: &live.Source{Manifest: manifest, Referer: p.referer}}, nil
	}
	vod, err := hls.ParseVOD(media.url, media.text, p.referer, quality)
	if err != nil {
		return nil, err
	}
	if master != "" {
		// 多轨清单必须从主清单起播，单独发送视频分片会丢失外部音轨。
		vod.URL, vod.Text = p.url, master
		vod.Segments, vod.FirstTS = nil, nil
	}
	return &HTTPMedia{VOD: vod}, nil
}

func httpQualities(ctx context.Context, song string) ([]model.MediaQuality, error) {
	original := func(f model.Format) []model.MediaQuality {
		return []model.MediaQuality{{Label: model.Original.Label(), Formats: []model.Format{f}}}
	}
	if f := originalFormat(song); f != "" {
		return original(f), nil
	}
	media, list, err := probe(ctx, song)
	if err != nil {
		return nil, err
	}
	if list == nil {
		if media.Container == MP4 {
			return original(model.MP4), nil
		}
		return nil, nil
	}
	variants, err := hls.Variants(list.text)
	if err != nil {
		return nil, err
	}
	if len(variants) == 0 {
		if !hls.IsVOD(list.text) {
			return nil, nil
		}
		vod, err := hls.ParseVOD(list.url, list.text, list.referer, model.Original)
		if err != nil {
			return nil, err
		}
		return []model.MediaQuality{vodQuality(model.Original, model.Original.Label(), vod.Segments != nil)}, nil
	}

	// 逐档读取媒体清单，确认是点播以及能否拼接；个别档位失败不影响其余档位。
	items := make([]*model.MediaQuality, len(variants))
	errs := make([]error, len(variants))
	err = parallel.Each(ctx, 4, len(variants), func(ctx context.Context, i int) error {
		items[i], errs[i] = list.quality(ctx, variants[i])
		return nil
	})
	if err != nil {
		return nil, err
	}
	var result []model.MediaQuality
	for _, item := range items {
		if item != nil {
			result = append(result, *item)
		}
	}
	if len(result) == 0 {
		return nil, errors.Join(errs...)
	}
	return result, nil
}

// quality 读取一档的媒体清单，直播返回 nil。
func (p *playlist) quality(ctx context.Context, v hls.Variant) (*model.MediaQuality, error) {
	u, err := upstream.ResolveURL(p.url, v.URI)
	if err != nil {
		return nil, err
	}
	media, err := fetchPlaylist(ctx, u, p.referer)
	if err != nil || !hls.IsVOD(media.text) {
		return nil, err
	}
	vod, err := hls.ParseVOD(media.url, media.text, p.referer, v.Quality)
	if err != nil {
		return nil, err
	}
	label := fmt.Sprintf("%dP", v.Height)
	switch v.Quality {
	case model.Original:
		label = model.Original.Label()
	case model.P720P60, model.P1080P60:
		label += "60"
	}
	return new(vodQuality(v.Quality, label, !v.Separate && vod.Segments != nil)), nil
}
