package hls

import (
	"context"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"karamas/core/media/virtualfile"
	"karamas/core/parallel"
	"karamas/core/upstream"
)

const (
	headParallel  = 16
	headTimeout   = 5 * time.Second
	concatTimeout = 10 * time.Second
)

// ConcatTS 把点播分片按顺序映射成一个 TS 文件，准备阶段只读取各分片的长度。
// aligned 表示每个分片都由完整的 TS 包组成，可以改写时间戳；未对齐时仍可按原始字节播放。
func ConcatTS(ctx context.Context, vod *VOD) (file *virtualfile.File, aligned bool, err error) {
	if len(vod.Segments) == 0 {
		return nil, false, upstream.Invalid("分片需要 HLS 标签，不能直接拼接")
	}
	ctx, cancel := context.WithTimeout(ctx, concatTimeout)
	defer cancel()
	sizes := make([]int64, len(vod.Segments))
	err = parallel.Each(ctx, headParallel, len(sizes), func(ctx context.Context, i int) (err error) {
		sizes[i], err = segmentSize(ctx, vod.Segments[i].URL, vod.Referer)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	aligned = true
	for _, size := range sizes {
		aligned = aligned && size%PacketSize == 0
	}
	return concat(vod.Segments, sizes), aligned, nil
}

func concat(segments []Segment, sizes []int64) *virtualfile.File {
	file := &virtualfile.File{MIME: virtualfile.MIMETS}
	for i, s := range segments {
		start := file.Size
		file.Size += sizes[i]
		file.Sources = append(file.Sources, virtualfile.Source{URL: s.URL.String(), Size: sizes[i]})
		file.Extents = append(file.Extents, virtualfile.Extent{Output: upstream.Range{Start: start, End: file.Size}, Source: i})
		// 起点向上取整，保证不早于分片实际开始的时间。
		file.SeekPoints = append(file.SeekPoints, virtualfile.SeekPoint{
			Milliseconds: int64((s.Start + time.Millisecond - 1) / time.Millisecond),
			Offset:       start,
		})
	}
	return file
}

// segmentRequest 创建读取分片的请求，请求头与播放时一致。
func segmentRequest(ctx context.Context, method string, u *url.URL, referer string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, upstream.Invalid("媒体地址无效")
	}
	req.Header.Set("User-Agent", upstream.UserAgent(u.String()))
	req.Header.Set("Referer", referer)
	req.Header.Set("Accept-Encoding", "identity")
	return req, nil
}

func segmentSize(ctx context.Context, u *url.URL, referer string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, headTimeout)
	defer cancel()
	req, err := segmentRequest(ctx, http.MethodHead, u, referer)
	if err != nil {
		return 0, err
	}
	resp, err := upstream.Client.Do(req)
	if err != nil {
		return 0, upstream.StripURL(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, &upstream.StatusError{Action: "读取分片长度失败", Code: resp.StatusCode}
	}
	// 有的 CDN 只给出通用二进制类型。没有 .ts 后缀时，须由响应确认媒体类型。
	contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if contentType != virtualfile.MIMETS && !strings.HasSuffix(strings.ToLower(u.Path), ".ts") {
		return 0, upstream.Invalid("无法确认 TS 分片格式")
	}
	if resp.ContentLength <= 0 {
		return 0, upstream.Invalid("分片缺少有效的 Content-Length")
	}
	return resp.ContentLength, nil
}
