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
	URL     string
	Size    int64
	Referer string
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

// Span 从上游 Source 的 Offset 起填满 Data。
type Span struct {
	Source int
	Offset int64
	Data   []byte
}

// Plan 从 offset 起填写 p 中属于文件头的部分，返回其余各段应从上游何处读取，不做网络请求。
func (f *File) Plan(p []byte, offset int64) ([]Span, error) {
	if offset < 0 || offset+int64(len(p)) > f.Size {
		return nil, upstream.Invalid("读取范围超出文件：%d+%d/%d", offset, len(p), f.Size)
	}
	if offset < int64(len(f.Prefix)) {
		n := copy(p, f.Prefix[offset:])
		p, offset = p[n:], offset+int64(n)
	}
	var spans []Span
	first := sort.Search(len(f.Extents), func(i int) bool { return f.Extents[i].Output.End > offset })
	for _, e := range f.Extents[first:] {
		if len(p) == 0 {
			break
		}
		n := min(e.Output.End-offset, int64(len(p)))
		start := e.SourceStart + offset - e.Output.Start
		// 上游连续的样本合并成一次读取。
		if i := len(spans) - 1; i >= 0 && spans[i].Source == e.Source && spans[i].Offset+int64(len(spans[i].Data)) == start {
			spans[i].Data = spans[i].Data[:int64(len(spans[i].Data))+n]
		} else {
			spans = append(spans, Span{e.Source, start, p[:n]})
		}
		p, offset = p[n:], offset+n
	}
	return spans, nil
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
