package live

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"karamas/core/media/hls"
	"karamas/core/media/mp4"
	"karamas/core/media/virtualfile"
	"karamas/core/model"
	"karamas/core/parallel"
	"karamas/core/upstream"
)

const (
	maxManifestBytes = 2 << 20
	maxInitBytes     = 1 << 20
	maxSegmentBytes  = 32 << 20
	// cacheBytes 已解密分片占用的内存上限，用于设备重试和分段读取。
	cacheBytes = 48 << 20

	refreshInterval = time.Second
	playlistLength  = 10
	// edgeDistance 起播前检查的分片与直播边缘的距离，最新的分片可能尚未就绪。
	edgeDistance = 2

	mimeAudio = "audio/mp4"
)

// 轨道的资源名前缀，顺序与 manifest.tracks 一致。
var trackNames = [2]string{"video", "audio"}

// dash 把动态 DASH 清单映射为 fMP4 HLS，按需解密分片并保留媒体时间戳。
type dash struct {
	source    *Source
	requested model.Quality
	tracks    [2]*mp4.Track
	// delays 各轨时间戳延后的毫秒数。
	delays [2]int

	refresh parallel.Lock
	current atomic.Pointer[manifest]

	mu    sync.Mutex
	cache []*cached
}

type segmentKey struct {
	track  int
	number int64
}

// cached 同一分片的并发请求共用一次下载，失败或取消后由下一个请求重试。
type cached struct {
	segmentKey
	gate parallel.Lock
	data []byte
}

func newDASH(ctx context.Context, source *Source, quality model.Quality, audioDelay int) (*dash, error) {
	d := &dash{source: source, requested: quality, refresh: parallel.NewLock(), delays: [2]int{max(-audioDelay, 0), max(audioDelay, 0)}}
	m, err := d.fetchManifest(ctx)
	if err != nil {
		return nil, err
	}
	d.current.Store(m)
	// 交给播放端前读取两条轨道的真实分片，提前发现缺失的密钥和不支持的格式。
	return d, parallel.Each(ctx, 2, 2, func(ctx context.Context, i int) error {
		r := m.tracks[i]
		if len(r.segments) == 0 {
			return upstream.Invalid("%s分片尚未就绪", [2]string{"视频", "音频"}[i])
		}
		_, data, err := upstream.Fetch(ctx, r.init, source.Referer, maxInitBytes)
		if err != nil {
			return err
		}
		if d.tracks[i], err = mp4.NewTrack(data); err != nil {
			return err
		}
		if d.tracks[i].Timescale != r.timescale {
			return upstream.Invalid("清单与 MP4 时间基不一致")
		}
		_, err = d.segment(ctx, segmentKey{i, max(r.last()-edgeDistance, r.first)})
		return err
	})
}

func (d *dash) fetchManifest(ctx context.Context) (*manifest, error) {
	effective, data, err := upstream.Fetch(ctx, d.source.Manifest, d.source.Referer, maxManifestBytes)
	if err != nil {
		return nil, err
	}
	return parseManifest(data, effective, d.requested)
}

func (d *dash) quality() model.Quality {
	switch height := d.current.Load().tracks[0].height; {
	case height <= 240:
		return model.P240
	case height <= 360:
		return model.P360
	case height <= 480:
		return model.P480
	case height <= 720:
		return model.P720
	default:
		return model.P1080
	}
}

// latest 返回最新的清单，短时间内的多次请求共用一次刷新。
func (d *dash) latest(ctx context.Context) (*manifest, error) {
	if err := d.refresh.Lock(ctx); err != nil {
		return nil, err
	}
	defer d.refresh.Unlock()
	old := d.current.Load()
	if time.Since(old.refreshed) < refreshInterval {
		return old, nil
	}
	next, err := d.fetchManifest(ctx)
	if err != nil {
		return nil, err
	}
	if next.period != old.period || !next.tracks[0].continues(old.tracks[0]) || !next.tracks[1].continues(old.tracks[1]) {
		return nil, upstream.Invalid("直播初始化信息或时间轴已变化，请重新播放")
	}
	d.current.Store(next)
	return next, nil
}

func (d *dash) Resource(ctx context.Context, name string) (*hls.Resource, error) {
	if name == "master.m3u8" {
		m, err := d.latest(ctx)
		if err != nil {
			return nil, err
		}
		video, audio := m.tracks[0], m.tracks[1]
		text, err := hls.MasterPlaylist(video.codecs, audio.codecs, video.bandwidth+audio.bandwidth)
		return &hls.Resource{Playlist: text}, err
	}
	for i, track := range trackNames {
		rest, ok := strings.CutPrefix(name, track)
		if !ok {
			continue
		}
		mime := virtualfile.MIMEMP4
		if track == "audio" {
			mime = mimeAudio
		}
		switch rest {
		case ".m3u8":
			m, err := d.latest(ctx)
			if err != nil {
				return nil, err
			}
			text, err := playlist(m.tracks[i], track)
			return &hls.Resource{Playlist: text}, err
		case "-init.mp4":
			return &hls.Resource{Data: d.tracks[i].Initialization, MIME: mime}, nil
		}
		value, prefixed := strings.CutPrefix(rest, "-")
		value, suffixed := strings.CutSuffix(value, ".m4s")
		if n, err := strconv.ParseInt(value, 10, 64); prefixed && suffixed && err == nil {
			data, err := d.segment(ctx, segmentKey{i, n})
			return &hls.Resource{Data: data, MIME: mime}, err
		}
	}
	return nil, hls.ErrExpired
}

// segment 返回解密并调整过时间戳的分片。已缓存的分片滚出清单后仍可读取。
func (d *dash) segment(ctx context.Context, key segmentKey) ([]byte, error) {
	c := d.entry(key)
	if err := c.gate.Lock(ctx); err != nil {
		return nil, err
	}
	defer c.gate.Unlock()
	if c.data != nil {
		return c.data, nil
	}
	if !d.holds(c) {
		// 等待期间前一个请求失败，条目已移除。换用缓存里的条目，结果才能留给后面的请求。
		return d.segment(ctx, key)
	}
	data, err := d.download(ctx, key)
	d.mu.Lock()
	defer d.mu.Unlock()
	c.data = data
	d.trim(c)
	return data, err
}

func (d *dash) download(ctx context.Context, key segmentKey) ([]byte, error) {
	r := d.current.Load().tracks[key.track]
	if key.number < r.first || key.number > r.last() {
		return nil, hls.ErrExpired
	}
	_, data, err := upstream.Fetch(ctx, r.segments[key.number-r.first].url, d.source.Referer, maxSegmentBytes)
	if err != nil {
		return nil, err
	}
	track := d.tracks[key.track]
	if err := track.Decrypt(data, d.source.Keys); err != nil {
		return nil, err
	}
	if err := mp4.DelayFragment(data, track.Timescale, d.delays[key.track]); err != nil {
		return nil, err
	}
	return data, nil
}

func (d *dash) entry(key segmentKey) *cached {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.cache {
		if c.segmentKey == key {
			return c
		}
	}
	c := &cached{segmentKey: key, gate: parallel.NewLock()}
	d.cache = append(d.cache, c)
	return c
}

func (d *dash) holds(c *cached) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Contains(d.cache, c)
}

// trim 在 last 下载结束后整理缓存：移除失败的 last，并从最早的分片起清理到上限以内，跳过仍在下载的。调用时持有 mu。
func (d *dash) trim(last *cached) {
	if last.data == nil {
		d.cache = slices.DeleteFunc(d.cache, func(c *cached) bool { return c == last })
	}
	total := 0
	for _, c := range d.cache {
		total += len(c.data)
	}
	d.cache = slices.DeleteFunc(d.cache, func(c *cached) bool {
		evict := total > cacheBytes && c.data != nil
		if evict {
			total -= len(c.data)
		}
		return evict
	})
}

func playlist(r *representation, name string) (string, error) {
	if len(r.segments) == 0 {
		return "", upstream.Invalid("直播时间轴为空")
	}
	skip := max(len(r.segments)-playlistLength, 0)
	target, scale := int64(1), int64(r.timescale)
	for _, s := range r.segments[skip:] {
		target = max(target, (s.duration+scale-1)/scale)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-MAP:URI=\"%s-init.mp4\"\n", target, r.first+int64(skip), name)
	for i, s := range r.segments[skip:] {
		fmt.Fprintf(&out, "#EXTINF:%.6f,\n%s-%d.m4s\n", float64(s.duration)/float64(scale), name, r.first+int64(skip+i))
	}
	return out.String(), nil
}
