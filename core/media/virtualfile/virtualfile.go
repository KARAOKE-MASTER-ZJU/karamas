// Package virtualfile 把一个或多个上游媒体映射成单个可定位的文件。
package virtualfile

import "karamas/core/upstream"

const (
	MIMEMP4 = "video/mp4"
	MIMETS  = "video/mp2t"
)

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

// File 由内存中的文件头和上游数据段组成的文件。
type File struct {
	MIME       string
	Prefix     []byte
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
func (f *File) Plan(r upstream.Range) ([]Part, error) { panic("未移植") }

// WarmupRange 返回目标时间之前最近的关键帧或分片起点开始的预取范围。
func (f *File) WarmupRange(seconds int) upstream.Range { panic("未移植") }
