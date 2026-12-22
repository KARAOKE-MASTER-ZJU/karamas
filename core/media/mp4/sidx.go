package mp4

import (
	"math"

	"karamas/core/upstream"
)

const maxSegments = 8192

// Index 单轨 fMP4 的分片索引。
type Index struct {
	Timescale uint32
	Segments  []Segment
}

// Segment 索引中的一个分片。
type Segment struct {
	upstream.Range
	Ticks uint32
}

// Seconds 返回分片时长。
func (x *Index) Seconds(s Segment) float64 { return float64(s.Ticks) / float64(x.Timescale) }

// ParseIndex 解析 sidx。position 是它在源文件中的位置，分片不能超出 total。
func ParseIndex(data []byte, position, total int64) (*Index, error) {
	b, err := one(data)
	if err != nil {
		return nil, err
	}
	if b.kind() != "sidx" {
		return nil, upstream.Invalid("分片索引不是 sidx")
	}
	r := reader{data: b.body()}
	version, _ := r.full()
	r.u32() // reference_ID
	index := &Index{Timescale: r.u32()}
	if r.err == nil && (version > 1 || index.Timescale == 0) {
		return nil, upstream.Invalid("不支持的 sidx")
	}
	r.sized(version) // earliest_presentation_time
	first := r.sized(version)
	r.u16() // reserved
	count := int(r.u16())
	if r.err != nil {
		return nil, r.err
	}
	if count == 0 || count > maxSegments {
		return nil, upstream.Invalid("不支持的分片数量：%d", count)
	}
	if first > math.MaxInt64/2 {
		return nil, upstream.Invalid("分片偏移溢出")
	}
	offset := position + int64(len(b)) + int64(first)
	index.Segments = make([]Segment, count)
	for i := range index.Segments {
		// 最高位为 1 表示引用下一级索引。
		size, ticks := r.u32(), r.u32()
		r.u32() // SAP
		if r.err != nil {
			return nil, r.err
		}
		if size>>31 != 0 || size < 8 || ticks == 0 {
			return nil, upstream.Invalid("不支持的索引分片")
		}
		end := offset + int64(size)
		if end > total {
			return nil, upstream.Invalid("索引分片超出源文件")
		}
		index.Segments[i] = Segment{upstream.Range{Start: offset, End: end}, ticks}
		offset = end
	}
	if len(r.data) != 0 {
		return nil, upstream.Invalid("sidx 长度不匹配")
	}
	return index, nil
}
