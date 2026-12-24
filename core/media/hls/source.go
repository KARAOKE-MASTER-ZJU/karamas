package hls

import (
	"bytes"
	"context"
	"sort"

	"karamas/core/media/mp4"
	"karamas/core/parallel"
	"karamas/core/upstream"
)

// Source 经本机代理的一条分轨。地址失效时换用其他 CDN 或重新取源，字节内容保持不变。
type Source struct {
	// Size 上游文件的总长。
	Size  int64
	index []byte

	// gate 每次只允许一个读取：后续读取沿用成功的 CDN 和刷新结果。以下字段由它保护。
	gate  parallel.Lock
	track *Track
	delay *fragmentDelay
}

func newSource(ctx context.Context, track *Track, delay int) (*Source, *mp4.Index, error) {
	selected := *track
	s := &Source{gate: parallel.NewLock(), track: &selected}
	var index *mp4.Index
	err := s.track.recover(ctx, prepareBudget, func(ctx context.Context, url string, _ bool) (err error) {
		if s.index, s.Size, err = loadIndex(ctx, track, url); err != nil {
			return err
		}
		if index, err = mp4.ParseIndex(s.index, track.Index.Start, s.Size); err != nil || delay == 0 {
			return err
		}
		initialization, err := upstream.FetchRange(ctx, url, track.Init, s.Size, upstream.Referer(url))
		if err != nil {
			return err
		}
		timescale, err := mp4.Timescale(initialization)
		s.delay = &fragmentDelay{milliseconds: delay, timescale: timescale, segments: index.Segments, patches: make(map[int64][]mp4.Patch)}
		return err
	})
	return s, index, err
}

// Read 读取一段媒体数据，调用方应按块读取，避免一次请求过大。
func (s *Source) Read(ctx context.Context, r upstream.Range) (data []byte, err error) {
	if err := s.gate.Lock(ctx); err != nil {
		return nil, err
	}
	defer s.gate.Unlock()
	original := *s.track
	err = s.track.recover(ctx, readBudget, func(ctx context.Context, url string, refreshed bool) (err error) {
		ctx, cancel := context.WithTimeout(ctx, attemptTimeout)
		defer cancel()
		if refreshed {
			index, size, err := loadIndex(ctx, &original, url)
			if err != nil {
				return err
			}
			if size != s.Size || !bytes.Equal(index, s.index) {
				return upstream.Invalid("重新取源后的 HLS 索引已变化，请重新播放")
			}
		}
		if data, err = upstream.FetchRange(ctx, url, r, s.Size, upstream.Referer(url)); err != nil || s.delay == nil {
			return err
		}
		return s.delay.apply(ctx, url, s.Size, r, data)
	})
	return data, err
}

// fragmentDelay 改写响应中各分片的时间戳，媒体数据和文件布局不变。
type fragmentDelay struct {
	milliseconds int
	timescale    uint32
	segments     []mp4.Segment
	// patches 按分片起点保存要改写的字节。
	patches map[int64][]mp4.Patch
}

// apply 就地改写 data，data 对应源文件的 r。
func (d *fragmentDelay) apply(ctx context.Context, url string, total int64, r upstream.Range, data []byte) error {
	first := sort.Search(len(d.segments), func(i int) bool { return d.segments[i].End > r.Start })
	for _, segment := range d.segments[first:] {
		if segment.Start >= r.End {
			break
		}
		patches, ok := d.patches[segment.Start]
		if !ok {
			// 从分片中间开始读取时，需要单独取得它的元数据。
			var prefix []byte
			if segment.Start >= r.Start {
				prefix = data[segment.Start-r.Start : min(segment.End, r.End)-r.Start]
			}
			fragment, err := mp4.LoadFragment(ctx, url, total, segment.Range, prefix)
			if err != nil {
				return err
			}
			if patches, err = fragment.DelayPatches(d.timescale, d.milliseconds); err != nil {
				return err
			}
			d.patches[segment.Start] = patches
		}
		for _, p := range patches {
			start, end := max(r.Start, p.Offset), min(r.End, p.Offset+int64(len(p.Before)))
			if start >= end {
				continue
			}
			target := data[start-r.Start : end-r.Start]
			if !bytes.Equal(target, p.Before[start-p.Offset:end-p.Offset]) {
				return upstream.Invalid("HLS 分片时间戳已变化，请重新播放")
			}
			copy(target, p.After[start-p.Offset:end-p.Offset])
		}
	}
	return nil
}
