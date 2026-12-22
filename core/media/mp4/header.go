package mp4

import (
	"math"

	"karamas/core/upstream"
)

// timeHeader mvhd、mdhd 或 tkhd 中与时间有关的字段位置，偏移相对整个 box。
type timeHeader struct {
	version uint8
	// timescale tkhd 没有时间刻度，为 0。
	timescale uint32
	// trackID 只有 tkhd 有。
	trackID        uint32
	trackIDOffset  int
	durationOffset int
	duration       uint64
}

func parseTimeHeader(b box) (timeHeader, error) {
	r := reader{data: b.body()}
	var h timeHeader
	h.version, _ = r.full()
	if h.version > 1 {
		return h, upstream.Invalid("不支持的 %s 版本", b.kind())
	}
	// 创建时间和修改时间。
	r.sized(h.version)
	r.sized(h.version)
	if b.kind() == "tkhd" {
		h.trackIDOffset = len(b) - len(r.data)
		h.trackID = r.u32()
		r.u32()
	} else if h.timescale = r.u32(); h.timescale == 0 && r.err == nil {
		return h, upstream.Invalid("%s 的时间刻度为零", b.kind())
	}
	h.durationOffset = len(b) - len(r.data)
	h.duration = r.sized(h.version)
	return h, r.err
}

// withDuration 复制头部并更新时长。
func withDuration(b box, duration uint64) (box, error) {
	h, err := parseTimeHeader(b)
	if err != nil {
		return nil, err
	}
	out := append(box(nil), b...)
	if h.version == 1 {
		be.PutUint64(out[h.durationOffset:], duration)
	} else if duration <= math.MaxUint32 {
		be.PutUint32(out[h.durationOffset:], uint32(duration))
	} else {
		return nil, upstream.Invalid("MP4 时长超出 32 位")
	}
	return out, nil
}

// handler 返回轨道的处理类型，如 vide、soun。
func handler(trak box) string {
	b, err := child(trak, "mdia", "hdlr")
	if err != nil || len(b.body()) < 12 {
		return ""
	}
	return string(b.body()[8:12])
}

// delayed 报告轨道是否为偏移的对象：正值延后声音，负值延后画面。
func delayed(trak box, audioDelay int) bool {
	return audioDelay > 0 && handler(trak) == "soun" || audioDelay < 0 && handler(trak) == "vide"
}

// edit 编辑列表中的一段。
type edit struct {
	duration uint64
	time     int64
	rate     uint32
}

const normalRate = 0x00010000

func parseEdits(elst box) ([]edit, error) {
	r := reader{data: elst.body()}
	version, _ := r.full()
	if version > 1 {
		return nil, upstream.Invalid("不支持的编辑列表版本")
	}
	count, size := int(r.u32()), 12
	if version == 1 {
		size = 20
	}
	if r.err != nil || len(r.data)%size != 0 || count != len(r.data)/size {
		return nil, upstream.Invalid("编辑列表长度无效")
	}
	edits := make([]edit, count)
	for i := range edits {
		e := &edits[i]
		e.duration = r.sized(version)
		if version == 1 {
			e.time = int64(r.u64())
		} else {
			e.time = int64(int32(r.u32()))
		}
		e.rate = r.u32()
	}
	return edits, nil
}

// delayTrack 在原编辑列表前加入空白时间或延长已有的空白，保留编码器裁剪和播放速率。presentation 是没有编辑列表时的播放时长。
func delayTrack(trak box, delay, presentation uint64) (box, error) {
	children, err := parse(trak.body())
	if err != nil {
		return nil, err
	}
	edits := []edit{{delay, -1, normalRate}}
	edts := find(children, "edts")
	if edts == nil {
		edits = append(edits, edit{presentation, 0, normalRate})
	} else {
		elst, err := child(edts, "elst")
		if err != nil {
			return nil, err
		}
		previous, err := parseEdits(elst)
		if err != nil {
			return nil, err
		}
		if len(previous) > 0 && previous[0].time == -1 {
			// 开头已有空白时合并，部分播放器只识别一段。
			previous[0].duration += delay
			edits = previous
		} else {
			edits = append(edits, previous...)
		}
	}
	body := []byte{1, 0, 0, 0}
	body = be.AppendUint32(body, uint32(len(edits)))
	for _, e := range edits {
		body = be.AppendUint64(body, e.duration)
		body = be.AppendUint64(body, uint64(e.time))
		body = be.AppendUint32(body, e.rate)
	}
	elst := makeBox("elst", body)
	if edts == nil {
		return makeBox("trak", trak.body(), makeBox("edts", elst)), nil
	}
	if edts, err = replace(edts, "elst", elst); err != nil {
		return nil, err
	}
	return replace(trak, "edts", edts)
}
