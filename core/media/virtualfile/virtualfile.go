// Package virtualfile 把一个或多个上游媒体映射成单个可定位的文件。
package virtualfile

import (
	"sort"

	"karamas/core/upstream"
)

const (
	MIMEMP4 = "video/mp4"
	MIMETS  = "video/mp2t"
)

// warmupBytes 定位时一次预取的数据量。
const warmupBytes = 2 << 20

// Extent 输出文件的一段对应的上游位置。
type Extent struct {
	Output      upstream.Range
	Source      int
	SourceStart int64
}

// SeekPoint 关键帧或分片起点的时间和输出位置。
type SeekPoint struct {
	Milliseconds int64
	Offset       int64
}

// Source 一个上游文件。
type Source struct {
	URL  string
	Size int64
}

// File 由内存中的文件头和上游数据段组成的文件。
type File struct {
	MIME       string
	Prefix     []byte
	Sources    []Source
	Size       int64
	Extents    []Extent
	SeekPoints []SeekPoint
}

// Part 一次读取的组成部分：Header 为真时取自 Prefix，否则取自上游 Source。
type Part struct {
	Header bool
	Source int
	Range  upstream.Range
}

// Plan 把输出范围换算成按序读取的各部分，不做网络请求。
func (f *File) Plan(r upstream.Range) ([]Part, error) {
	if r.Start < 0 || r.Start > r.End || r.End > f.Size {
		return nil, upstream.Invalid("读取范围超出文件：%d-%d/%d", r.Start, r.End, f.Size)
	}
	var parts []Part
	p := r.Start
	if end := min(int64(len(f.Prefix)), r.End); p < end {
		parts = append(parts, Part{Header: true, Range: upstream.Range{Start: p, End: end}})
		p = end
	}
	first := sort.Search(len(f.Extents), func(i int) bool { return f.Extents[i].Output.End > p })
	for _, e := range f.Extents[first:] {
		if p >= r.End {
			break
		}
		end := min(e.Output.End, r.End)
		start := e.SourceStart + p - e.Output.Start
		source := upstream.Range{Start: start, End: start + end - p}
		p = end
		// 上游连续的样本合并成一次读取。
		if n := len(parts) - 1; n >= 0 && !parts[n].Header && parts[n].Source == e.Source && parts[n].Range.End == start {
			parts[n].Range.End = source.End
			continue
		}
		parts = append(parts, Part{Source: e.Source, Range: source})
	}
	return parts, nil
}

// WarmupRange 返回目标时间之前最近的关键帧或分片起点开始的预取范围。
func (f *File) WarmupRange(seconds int) upstream.Range {
	target := int64(seconds) * 1000
	start := int64(len(f.Prefix))
	if len(f.SeekPoints) > 0 {
		next := sort.Search(len(f.SeekPoints), func(i int) bool { return f.SeekPoints[i].Milliseconds > target })
		start = f.SeekPoints[max(next-1, 0)].Offset
	}
	return upstream.Range{Start: start, End: min(start+warmupBytes, f.Size)}
}

// Validate 校验各数据段都在对应上游的长度之内。
func (f *File) Validate() error {
	for _, e := range f.Extents {
		if e.Source >= len(f.Sources) || e.SourceStart+e.Output.Len() > f.Sources[e.Source].Size {
			return upstream.Invalid("媒体样本超出源文件")
		}
	}
	return nil
}
