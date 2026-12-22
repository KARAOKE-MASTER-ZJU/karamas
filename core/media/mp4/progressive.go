package mp4

import (
	"bytes"
	"context"

	"karamas/core/media/virtualfile"
	"karamas/core/upstream"
)

// PrepareProgressive 调整普通 MP4 的音视频时间轴，媒体数据仍按原文件的范围读取。audioDelay 的含义与 PrepareDASH 相同。
func PrepareProgressive(ctx context.Context, url string, audioDelay int) (*virtualfile.File, error) {
	ctx, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	src, err := openSource(ctx, url)
	if err != nil {
		return nil, err
	}
	var ftyp, moov []byte
	var retained, payloads []upstream.Range
	for rest := (upstream.Range{End: src.total}); rest.Len() > 0; {
		if len(retained) >= 128 {
			return nil, upstream.Invalid("MP4 顶层结构过于零碎")
		}
		kind, body, extent, err := src.boxAt(ctx, rest)
		if err != nil {
			return nil, err
		}
		rest.Start = extent.End
		switch kind {
		case "ftyp", "moov":
			slot := &ftyp
			if kind == "moov" {
				slot = &moov
			}
			if *slot != nil {
				return nil, upstream.Invalid("MP4 的 %s 重复", kind)
			}
			if *slot, err = src.metadata(ctx, extent); err != nil {
				return nil, err
			}
		case "moof", "sidx", "mfra":
			return nil, upstream.Invalid("分片 MP4 须通过分片索引处理")
		default:
			retained = append(retained, extent)
			if kind == "mdat" {
				payloads = append(payloads, upstream.Range{Start: body, End: extent.End})
			}
		}
	}
	if ftyp == nil || moov == nil || len(payloads) == 0 {
		return nil, upstream.Invalid("MP4 缺少文件类型、元数据或媒体数据")
	}
	root, err := one(moov)
	if err != nil {
		return nil, err
	}
	shifted, err := shiftMovie(root, audioDelay)
	if err != nil {
		return nil, err
	}
	// 块位置统一成 co64，改写位置时头部长度不再变化。
	if shifted, err = widenOffsets(shifted); err != nil {
		return nil, err
	}
	file := &virtualfile.File{MIME: virtualfile.MIMEMP4, Sources: []virtualfile.Source{{URL: url, Size: src.total}}}
	file.Size = int64(len(ftyp) + len(shifted))
	for _, r := range retained {
		file.Size = appendExtent(file, file.Size, 0, r)
	}
	if err := relocate(shifted, payloads, file.Extents); err != nil {
		return nil, err
	}
	file.Prefix = bytes.Join([][]byte{ftyp, shifted}, nil)
	return file, file.Validate()
}

// shiftMovie 延后音频或视频轨道，并更新影片时长。mvhd 移到最前，其余顺序不变。
func shiftMovie(moov box, audioDelay int) (box, error) {
	children, err := parse(moov.body())
	if err != nil {
		return nil, err
	}
	mvhd := find(children, "mvhd")
	if mvhd == nil {
		return nil, upstream.Invalid("MP4 缺少 mvhd")
	}
	movie, err := parseTimeHeader(mvhd)
	if err != nil {
		return nil, err
	}
	delay := delayTicks(max(audioDelay, -audioDelay), movie.timescale)
	duration := movie.duration
	parts := make([][]byte, 1, len(children))
	found := false
	for _, c := range children {
		switch {
		case c.kind() == "mvex":
			return nil, upstream.Invalid("分片 MP4 不能按普通 MP4 处理")
		case c.kind() == "mvhd":
			continue
		case c.kind() == "trak" && delayed(c, audioDelay):
			found = true
			tkhd, err := child(c, "tkhd")
			if err != nil {
				return nil, err
			}
			h, err := parseTimeHeader(tkhd)
			if err != nil {
				return nil, err
			}
			extended := h.duration + delay
			if extended < delay {
				return nil, upstream.Invalid("MP4 时长溢出")
			}
			duration = max(duration, extended)
			if tkhd, err = withDuration(tkhd, extended); err != nil {
				return nil, err
			}
			if c, err = delayTrack(c, delay, h.duration); err != nil {
				return nil, err
			}
			if c, err = replace(c, "tkhd", tkhd); err != nil {
				return nil, err
			}
		}
		parts = append(parts, c)
	}
	if !found {
		return nil, upstream.Invalid("MP4 缺少需要调整的音视频轨道")
	}
	if parts[0], err = withDuration(mvhd, duration); err != nil {
		return nil, err
	}
	return makeBox("moov", parts...), nil
}

// widenOffsets 把 stco 换成 co64，加密 MP4 的辅助信息也记录文件位置，直接拒绝。
func widenOffsets(b box) (box, error) {
	switch b.kind() {
	case "saio", "senc":
		return nil, upstream.Invalid("加密 MP4 不支持调整时间轴")
	case "stco":
		r := reader{data: b.body()}
		head := r.bytes(8)
		if r.err != nil || len(r.data)%4 != 0 || int(be.Uint32(head[4:])) != len(r.data)/4 {
			return nil, upstream.Invalid("MP4 块位置表长度无效")
		}
		wide := make([]byte, 0, 2*len(r.data))
		for len(r.data) > 0 {
			wide = be.AppendUint64(wide, uint64(r.u32()))
		}
		return makeBox("co64", head, wide), nil
	case "moov", "trak", "mdia", "minf", "stbl":
		children, err := parse(b.body())
		if err != nil {
			return nil, err
		}
		parts := make([][]byte, len(children))
		for i, c := range children {
			if parts[i], err = widenOffsets(c); err != nil {
				return nil, err
			}
		}
		return makeBox(b.kind(), parts...), nil
	}
	return b, nil
}

// relocate 把 co64 中的源文件位置就地换成输出位置。
func relocate(moov box, payloads []upstream.Range, extents []virtualfile.Extent) error {
	traks, err := childrenOf(moov, "trak")
	if err != nil {
		return err
	}
	for _, trak := range traks {
		co64, err := child(trak, "mdia", "minf", "stbl", "co64")
		if err != nil {
			return err
		}
		body := co64.body()
		if len(body) < 8 || len(body)%8 != 0 || int(be.Uint32(body[4:])) != len(body)/8-1 {
			return upstream.Invalid("MP4 块位置表长度无效")
		}
		for entry := body[8:]; len(entry) > 0; entry = entry[8:] {
			offset, ok := mapOffset(int64(be.Uint64(entry)), payloads, extents)
			if !ok {
				return upstream.Invalid("MP4 样本块超出媒体数据")
			}
			be.PutUint64(entry, uint64(offset))
		}
	}
	return nil
}

func mapOffset(offset int64, payloads []upstream.Range, extents []virtualfile.Extent) (int64, bool) {
	for _, p := range payloads {
		if offset < p.Start || offset >= p.End {
			continue
		}
		for _, e := range extents {
			if offset >= e.SourceStart && offset < e.SourceStart+e.Output.Len() {
				return e.Output.Start + offset - e.SourceStart, true
			}
		}
	}
	return 0, false
}
