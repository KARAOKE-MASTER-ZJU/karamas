package session

import (
	"context"
	"errors"

	"karamas/core/media/cache"
	"karamas/core/media/hls"
	"karamas/core/media/virtualfile"
	"karamas/core/parallel"
	"karamas/core/upstream"
)

// MIMEHLS HLS 清单的媒体类型。
const MIMEHLS = "application/vnd.apple.mpegurl"

// PlayerType 本机播放器应使用的播放方式。
type PlayerType string

const (
	PlayerNative PlayerType = "native"
	PlayerHLS    PlayerType = "hls"
	PlayerFLV    PlayerType = "flv"
)

// Media 准备好的媒体。
type Media interface {
	// MIME 投屏元数据使用的类型，未知时为空。
	MIME() string
	Player() PlayerType
	// Resource 返回会话路径下的资源，name 是代次之后的部分；资源不存在或已移出直播窗口时返回 hls.ErrExpired。
	Resource(ctx context.Context, name string) (Resource, error)
}

// Resource 媒体服务要返回的内容：Playlist、*Remote 或 *Content。
type Resource interface{ isResource() }

// Playlist 清单文本，每次都重新读取。
type Playlist string

// Remote 由上游提供、只做转发的文件。
type Remote struct {
	URL     string
	Referer string
	// Delay 非空时要先调整 TS 的声音偏移再输出。
	Delay *hls.TSDelay
}

// Content 本机可以任意定位读取的内容。
type Content struct {
	MIME string
	Size int64
	// ReadAt 从 offset 起填满 p，读不满时返回错误。
	ReadAt func(ctx context.Context, p []byte, offset int64) error
	// Open 登记一次响应，返回的 ctx 在响应应当中断时取消；不需要登记时为 nil。
	Open func(context.Context) (context.Context, context.CancelFunc)
}

func (Playlist) isResource() {}
func (*Remote) isResource()  {}
func (*Content) isResource() {}

// direct 上游的单个文件，设备也可以直接读取。
type direct struct {
	Remote
	mime   string
	player PlayerType
	// size FLV 播放器需要的文件大小，未知时为 0。
	size int64
	// adjustable 可以调整声音偏移；偏移不为 0 时会改用 file。
	adjustable bool
}

func (d *direct) MIME() string                                       { return d.mime }
func (d *direct) Player() PlayerType                                 { return d.player }
func (d *direct) Resource(context.Context, string) (Resource, error) { return &d.Remote, nil }

// file 本机拼接、按需从缓存读取的虚拟文件。
type file struct {
	*virtualfile.File
	song *cache.Song
	// delay 可以调整声音偏移的 TS；其他格式的偏移已写入文件头。
	delay *hls.TSDelay
	// audioDelay 会话要求的声音偏移，为 0 时不改写内容。
	audioDelay int
}

func (s *Session) newFile(f *virtualfile.File, segmentReferer string) (*file, error) {
	song, err := cache.New(f.Sources, segmentReferer)
	if err != nil {
		return nil, err
	}
	return &file{File: f, song: song, audioDelay: s.audioDelay}, nil
}

func (f *file) MIME() string       { return f.File.MIME }
func (f *file) Player() PlayerType { return PlayerNative }
func (f *file) Resource(context.Context, string) (Resource, error) {
	return &Content{MIME: f.File.MIME, Size: f.Size, ReadAt: f.readAt, Open: f.song.OpenStream}, nil
}

// readAt 一次读取可能跨越交织的音视频样本，所需的缓存块并发下载。
func (f *file) readAt(ctx context.Context, p []byte, offset int64) error {
	parts, err := f.Plan(upstream.Range{Start: offset, End: offset + int64(len(p))})
	if err != nil {
		return err
	}
	spans := make([]cache.Span, 0, len(parts))
	for _, part := range parts {
		n := part.Range.Len()
		if part.Header {
			copy(p[:n], f.Prefix[part.Range.Start:part.Range.End])
		} else {
			spans = append(spans, cache.Span{Source: part.Source, Offset: part.Range.Start, Data: p[:n]})
		}
		p = p[n:]
	}
	if f.delay == nil || f.audioDelay == 0 {
		return f.song.Read(ctx, spans...)
	}
	return parallel.Each(ctx, 4, len(spans), func(ctx context.Context, i int) error {
		return f.delay.Read(ctx, f.song, spans[i])
	})
}

// tracks 音视频分轨生成的 HLS。
type tracks struct{ *hls.Playlists }

func (*tracks) MIME() string       { return MIMEHLS }
func (*tracks) Player() PlayerType { return PlayerHLS }
func (t *tracks) Resource(_ context.Context, name string) (Resource, error) {
	if text, ok := t.Playlist(name); ok {
		return Playlist(text), nil
	}
	source := t.Source(name)
	if source == nil {
		return nil, hls.ErrExpired
	}
	mime := virtualfile.MIMEMP4
	if name == "audio.mp4" {
		mime = "audio/mp4"
	}
	return &Content{MIME: mime, Size: source.Size, ReadAt: func(ctx context.Context, p []byte, offset int64) error {
		data, err := source.Read(ctx, upstream.Range{Start: offset, End: offset + int64(len(p))})
		copy(p, data)
		return err
	}}, nil
}

// stream 由清单引出资源的 HLS 点播或直播。
type stream struct {
	source interface {
		Resource(ctx context.Context, name string) (*hls.Resource, error)
	}
	live bool
	// adjustable 直播源自行处理声音偏移。
	adjustable bool
	// delay 可以调整声音偏移的点播 TS；audioDelay 为 0 时不改写内容。
	delay      *hls.TSDelay
	audioDelay int
}

func (*stream) MIME() string       { return MIMEHLS }
func (*stream) Player() PlayerType { return PlayerHLS }
func (s *stream) Resource(ctx context.Context, name string) (Resource, error) {
	r, err := s.source.Resource(ctx, name)
	switch {
	case err != nil:
		return nil, err
	case r.URL != nil:
		remote := &Remote{URL: r.URL.String(), Referer: r.Referer}
		if s.audioDelay != 0 {
			remote.Delay = s.delay
		}
		return remote, nil
	case r.Data != nil:
		return &Content{MIME: r.MIME, Size: int64(len(r.Data)), ReadAt: func(_ context.Context, p []byte, offset int64) error {
			copy(p, r.Data[offset:])
			return nil
		}}, nil
	default:
		return Playlist(r.Playlist), nil
	}
}

func isLive(m Media) bool {
	s, ok := m.(*stream)
	return ok && s.live
}

// DirectURL 返回设备直连时使用的地址：单个文件是上游地址，HLS 是本机清单地址加播放器读取分片所需的请求头。
func DirectURL(media Media, proxyURL string) (string, error) {
	switch m := media.(type) {
	case *direct:
		if m.player != PlayerFLV {
			return m.URL, nil
		}
	case *tracks:
		return proxyURL + "|" + m.RequestHeaders(), nil
	}
	return "", errors.New("未取得所选模式的直连媒体")
}

// FLVSize 返回 FLV 文件大小，不是 FLV 或大小未知时 ok 为 false。
func FLVSize(media Media) (size int64, ok bool) {
	d, isDirect := media.(*direct)
	if !isDirect || d.player != PlayerFLV || d.size <= 0 {
		return 0, false
	}
	return d.size, true
}
