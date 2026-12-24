package mp4

import (
	"context"
	"time"

	"karamas/core/upstream"
)

// Duration 读取远端普通 MP4 的时长。只下载定位 mvhd 所需的数据，元数据在文件末尾时也能找到。
func Duration(ctx context.Context, url, referer string) (time.Duration, error) {
	src, err := openSource(ctx, url, referer)
	if err != nil {
		return 0, err
	}
	rest := upstream.Range{End: src.total}
	for range 64 {
		kind, body, extent, err := src.boxAt(ctx, rest)
		if err != nil {
			return 0, err
		}
		switch kind {
		case "moov":
			rest = upstream.Range{Start: body, End: extent.End}
			continue
		case "mvhd":
			data, err := src.metadata(ctx, extent)
			if err != nil {
				return 0, err
			}
			b, err := one(data)
			if err != nil {
				return 0, err
			}
			h, err := parseTimeHeader(b)
			if err != nil {
				return 0, err
			}
			ms, ok := scale(h.duration, 1000, uint64(h.timescale), false)
			if !ok || ms > uint64(1<<63-1)/uint64(time.Millisecond) {
				return 0, upstream.Invalid("MP4 时长溢出")
			}
			return time.Duration(ms) * time.Millisecond, nil
		}
		rest.Start = extent.End
	}
	return 0, upstream.Invalid("MP4 缺少 mvhd")
}
