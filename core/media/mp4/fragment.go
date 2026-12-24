package mp4

import (
	"bytes"
	"context"
	"math"

	"karamas/core/upstream"
)

const (
	// maxMetadata 单个元数据 box 的大小上限。
	maxMetadata    = 16 << 20
	fragmentPrefix = 16 << 10
)

// source 一个长度已知的上游文件，start 起已读取的 data 直接复用。
type source struct {
	url     string
	referer string
	total   int64
	start   int64
	data    []byte
}

func (s *source) read(ctx context.Context, r upstream.Range) ([]byte, error) {
	if r.Start >= s.start && r.End <= s.start+int64(len(s.data)) {
		return s.data[r.Start-s.start : r.End-s.start], nil
	}
	return upstream.FetchRange(ctx, s.url, r, s.total, s.referer)
}

// boxAt 读取 r 开头的 box 头部，返回类型、数据起点和 box 的范围。
func (s *source) boxAt(ctx context.Context, r upstream.Range) (kind string, body int64, extent upstream.Range, err error) {
	head, err := s.read(ctx, upstream.Range{Start: r.Start, End: min(r.Start+16, r.End)})
	if err != nil {
		return "", 0, extent, err
	}
	size, header, err := boxSize(head)
	if err != nil {
		return "", 0, extent, err
	}
	if size == 0 {
		size = r.Len()
	}
	if size < int64(header) || size > r.Len() {
		return "", 0, extent, upstream.Invalid("MP4 box 超出所在范围")
	}
	return string(head[4:8]), r.Start + int64(header), upstream.Range{Start: r.Start, End: r.Start + size}, nil
}

// Fragment 一个 moof/mdat 分片的元数据。
type Fragment struct {
	// Offset moof 在源文件中的位置。
	Offset int64
	Moof   []byte
	// Media mdat 数据在源文件中的范围。
	Media upstream.Range
}

// LoadFragment 读取索引分片中的元数据，分片须正好包含一组 moof/mdat。prefix 是已读取的分片开头，可以为空。
func LoadFragment(ctx context.Context, url string, total int64, segment upstream.Range, prefix []byte) (*Fragment, error) {
	if len(prefix) < 16 {
		var err error
		prefix, err = upstream.FetchRange(ctx, url, upstream.Range{Start: segment.Start, End: min(segment.End, segment.Start+fragmentPrefix)}, total, upstream.Referer(url))
		if err != nil {
			return nil, err
		}
	}
	src := &source{url: url, referer: upstream.Referer(url), total: total, start: segment.Start, data: prefix}
	rest := segment
	for range 16 {
		kind, _, extent, err := src.boxAt(ctx, rest)
		if err != nil {
			return nil, err
		}
		rest.Start = extent.End
		if kind == "mdat" {
			return nil, upstream.Invalid("分片的媒体数据先于元数据")
		}
		if kind != "moof" {
			continue
		}
		if extent.Len() > maxMetadata {
			return nil, upstream.Invalid("分片元数据超出上限")
		}
		moof, err := src.read(ctx, extent)
		if err != nil {
			return nil, err
		}
		kind, body, media, err := src.boxAt(ctx, rest)
		if err != nil {
			return nil, err
		}
		if kind != "mdat" || media.End != segment.End {
			return nil, upstream.Invalid("分片须正好包含一组 moof/mdat")
		}
		return &Fragment{Offset: extent.Start, Moof: moof, Media: upstream.Range{Start: body, End: media.End}}, nil
	}
	return nil, upstream.Invalid("分片缺少 moof")
}

// Timescale 读取初始化段首条轨道的时间刻度。
func Timescale(initialization []byte) (uint32, error) {
	root, err := parse(initialization)
	if err != nil {
		return 0, err
	}
	moov := find(root, "moov")
	if moov == nil {
		return 0, upstream.Invalid("MP4 缺少 moov")
	}
	mdhd, err := child(moov, "trak", "mdia", "mdhd")
	if err != nil {
		return 0, err
	}
	h, err := parseTimeHeader(mdhd)
	return h.timescale, err
}

// DelayFragment 就地延后分片的解码时间，data 可以是完整分片或单独的 moof。
func DelayFragment(data []byte, timescale uint32, milliseconds int) error {
	if milliseconds == 0 {
		return nil
	}
	_, err := delayFragment(data, timescale, milliseconds)
	return err
}

func delayFragment(data []byte, timescale uint32, milliseconds int) (stamps []box, err error) {
	ticks := delayTicks(milliseconds, timescale)
	root, err := parse(data)
	if err != nil {
		return nil, err
	}
	for _, moof := range root {
		if moof.kind() != "moof" {
			continue
		}
		trafs, err := childrenOf(moof, "traf")
		if err != nil {
			return nil, err
		}
		for _, traf := range trafs {
			t, err := fragmentDecodeTime(traf)
			if err != nil {
				return nil, err
			}
			tfdt, err := child(traf, "tfdt")
			if err != nil {
				return nil, err
			}
			switch field := tfdt.body(); {
			case field[0] == 1 && t <= math.MaxUint64-ticks:
				be.PutUint64(field[4:], t+ticks)
			case field[0] == 0 && t+ticks <= math.MaxUint32:
				be.PutUint32(field[4:], uint32(t+ticks))
			default:
				return nil, upstream.Invalid("分片时间戳溢出")
			}
			stamps = append(stamps, tfdt)
		}
	}
	if len(stamps) == 0 {
		return nil, upstream.Invalid("分片缺少时间戳")
	}
	return stamps, nil
}

// Patch 源文件中需要改写的一段字节。
type Patch struct {
	Offset        int64
	Before, After []byte
}

// DelayPatches 计算延后分片时间戳要改写的字节，不修改 Moof。
func (f *Fragment) DelayPatches(timescale uint32, milliseconds int) ([]Patch, error) {
	shifted := bytes.Clone(f.Moof)
	stamps, err := delayFragment(shifted, timescale, milliseconds)
	if err != nil {
		return nil, err
	}
	patches := make([]Patch, len(stamps))
	for i, after := range stamps {
		start := offsetIn(shifted, after)
		// Moof 可能与即将改写的响应共用内存，须各自复制。
		patches[i] = Patch{Offset: f.Offset + int64(start), Before: bytes.Clone(f.Moof[start : start+len(after)]), After: bytes.Clone(after)}
	}
	return patches, nil
}
