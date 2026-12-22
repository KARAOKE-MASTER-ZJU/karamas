package mp4

import (
	"bytes"
	"math"
	"math/bits"

	"karamas/core/media/virtualfile"
	"karamas/core/upstream"
)

// builder 根据分片的样本信息生成普通 MP4 的头部和源文件映射，不读取媒体数据。
type builder struct {
	ftyp, mvhd box
	tracks     []*indexTrack
	samples    int
	// audioDelay 声音偏移毫秒数，正值延后声音，负值延后画面；通过编辑列表实现。
	audioDelay int
}

type indexTrack struct {
	source    int
	id        uint32
	trak      box
	timescale uint32
	// movieScale 来源文件 mvhd 的时间刻度，编辑列表的时长以它为单位。
	movieScale uint32
	defaults   sampleDefaults
	samples    []sample
	// blank 原编辑列表开头的空白毫秒数，由 build 写入。
	blank int64
}

// newBuilder 使用首个媒体源的初始化信息创建 builder，来源编号为 0。
func newBuilder(ftyp, moov []byte, audioDelay int) (*builder, error) {
	root, err := one(moov)
	if err != nil {
		return nil, err
	}
	mvhd, err := child(root, "mvhd")
	if err != nil {
		return nil, err
	}
	b := &builder{ftyp: ftyp, mvhd: mvhd, audioDelay: audioDelay}
	return b, b.addSource(0, moov)
}

// addSource 添加媒体源的轨道信息和默认样本参数。
func (b *builder) addSource(source int, moov []byte) error {
	root, err := one(moov)
	if err != nil {
		return err
	}
	mvhd, err := child(root, "mvhd")
	if err != nil {
		return err
	}
	movie, err := parseTimeHeader(mvhd)
	if err != nil {
		return err
	}
	traks, err := childrenOf(root, "trak")
	if err != nil {
		return err
	}
	for _, trak := range traks {
		t := &indexTrack{source: source, trak: trak, movieScale: movie.timescale}
		if t.id, t.timescale, err = trackHeader(trak); err != nil {
			return err
		}
		if b.track(source, t.id) != nil {
			return upstream.Invalid("MP4 轨道编号重复")
		}
		if t.defaults, err = trackDefaults(root, t.id); err != nil {
			return err
		}
		b.tracks = append(b.tracks, t)
	}
	return nil
}

// trackHeader 读取轨道编号和时间刻度。
func trackHeader(trak box) (id, timescale uint32, err error) {
	tkhd, err := child(trak, "tkhd")
	if err != nil {
		return 0, 0, err
	}
	track, err := parseTimeHeader(tkhd)
	if err != nil {
		return 0, 0, err
	}
	mdhd, err := child(trak, "mdia", "mdhd")
	if err != nil {
		return 0, 0, err
	}
	media, err := parseTimeHeader(mdhd)
	return track.trackID, media.timescale, err
}

func (b *builder) track(source int, id uint32) *indexTrack {
	for _, t := range b.tracks {
		if t.source == source && t.id == id {
			return t
		}
	}
	return nil
}

// addFragment 索引一个分片，样本必须全部位于 media 内。出错后 builder 不能继续使用。
func (b *builder) addFragment(source int, f *Fragment) error {
	root, err := one(f.Moof)
	if err != nil {
		return err
	}
	trafs, err := childrenOf(root, "traf")
	if err != nil {
		return err
	}
	for _, traf := range trafs {
		id, err := fragmentTrackID(traf)
		if err != nil {
			return err
		}
		t := b.track(source, id)
		if t == nil {
			return upstream.Invalid("分片引用了未知的轨道")
		}
		samples, err := fragmentSamples(traf, f.Offset, t.defaults)
		if err != nil {
			return err
		}
		var expected uint64
		if n := len(t.samples); n > 0 {
			expected = t.samples[n-1].decodeTime + uint64(t.samples[n-1].duration)
		}
		if samples[0].decodeTime != expected {
			return upstream.Invalid("分片时间轴不连续")
		}
		for _, s := range samples {
			if s.offset < f.Media.Start || s.end() > f.Media.End {
				return upstream.Invalid("样本超出分片的媒体数据")
			}
		}
		if b.samples += len(samples); b.samples > maxSamples {
			return upstream.Invalid("样本数量超出上限")
		}
		t.samples = append(t.samples, samples...)
	}
	return nil
}

// finish 生成可定位 MP4 的头部和源文件字节映射。
func (b *builder) finish(sources []virtualfile.Source) (*virtualfile.File, error) {
	if len(b.tracks) == 0 {
		return nil, upstream.Invalid("MP4 没有轨道")
	}
	for _, t := range b.tracks {
		if len(t.samples) == 0 {
			return nil, upstream.Invalid("MP4 轨道没有样本")
		}
	}
	// co64 的条目长度固定，先按零填好，确定头部长度后再写入实际位置。
	moov, err := b.moov()
	if err != nil {
		return nil, err
	}
	start := int64(len(b.ftyp) + len(moov) + 16)
	file := &virtualfile.File{MIME: virtualfile.MIMEMP4, Sources: sources}
	if file.SeekPoints, file.Size, err = b.layout(file, moov, start); err != nil {
		return nil, err
	}
	mdat := be.AppendUint32(nil, 1)
	mdat = append(mdat, "mdat"...)
	mdat = be.AppendUint64(mdat, uint64(file.Size-start+16))
	file.Prefix = bytes.Join([][]byte{b.ftyp, moov, mdat}, nil)
	return file, file.Validate()
}

// layout 按解码时间交错排列各轨样本，把输出位置写入 moov 的 co64。
func (b *builder) layout(file *virtualfile.File, moov box, position int64) (points []virtualfile.SeekPoint, end int64, err error) {
	traks, err := childrenOf(moov, "trak")
	if err != nil {
		return nil, 0, err
	}
	offsets := make([][]byte, len(b.tracks))
	video := -1
	for i, trak := range traks {
		co64, err := child(trak, "mdia", "minf", "stbl", "co64")
		if err != nil {
			return nil, 0, err
		}
		offsets[i] = co64.body()[8:]
		if video < 0 && handler(trak) == "vide" {
			video = i
		}
	}
	// 定位提示只用于预取，从画面关键帧开始；接收端仍按样本表精确定位。
	video = max(video, 0)
	shift := int64(max(-b.audioDelay, 0)) + b.tracks[video].blank
	next := make([]int, len(b.tracks))
	for {
		selected := -1
		for i, t := range b.tracks {
			if next[i] == len(t.samples) {
				continue
			}
			if selected < 0 || earlier(t.samples[next[i]].decodeTime, t.timescale, b.tracks[selected].samples[next[selected]].decodeTime, b.tracks[selected].timescale) {
				selected = i
			}
		}
		if selected < 0 {
			return points, position, nil
		}
		t := b.tracks[selected]
		s := t.samples[next[selected]]
		be.PutUint64(offsets[selected][next[selected]*8:], uint64(position))
		next[selected]++
		if selected == video && s.sync {
			ms, ok := scale(s.decodeTime, 1000, uint64(t.timescale), false)
			if !ok || ms > math.MaxInt64/2 {
				return nil, 0, upstream.Invalid("MP4 时间戳溢出")
			}
			points = append(points, virtualfile.SeekPoint{Milliseconds: int64(ms) + shift, Offset: position})
		}
		if position > math.MaxInt64-int64(s.size) {
			return nil, 0, upstream.Invalid("MP4 文件长度溢出")
		}
		position = appendExtent(file, position, t.source, upstream.Range{Start: s.offset, End: s.end()})
	}
}

// appendExtent 追加一段上游数据，与上一段相接时合并，返回新的输出位置。
func appendExtent(file *virtualfile.File, position int64, source int, r upstream.Range) int64 {
	end := position + r.Len()
	if n := len(file.Extents) - 1; n >= 0 {
		last := &file.Extents[n]
		if last.Source == source && last.SourceStart+last.Output.Len() == r.Start {
			last.Output.End = end
			return end
		}
	}
	file.Extents = append(file.Extents, virtualfile.Extent{Output: upstream.Range{Start: position, End: end}, Source: source, SourceStart: r.Start})
	return end
}

// earlier 比较两条轨道的时间：a/scaleA < b/scaleB。
func earlier(a uint64, scaleA uint32, b uint64, scaleB uint32) bool {
	h1, l1 := bits.Mul64(a, uint64(scaleB))
	h2, l2 := bits.Mul64(b, uint64(scaleA))
	return h1 < h2 || h1 == h2 && l1 < l2
}

// moov 根据样本信息生成头部，co64 的位置暂时为零。
func (b *builder) moov() (box, error) {
	movie, err := parseTimeHeader(b.mvhd)
	if err != nil {
		return nil, err
	}
	var duration uint64
	parts := make([][]byte, 1, len(b.tracks)+1)
	for i, t := range b.tracks {
		trak, presentation, err := t.build(uint32(i+1), movie.timescale, b.audioDelay)
		if err != nil {
			return nil, err
		}
		duration = max(duration, presentation)
		parts = append(parts, trak)
	}
	mvhd, err := withDuration(b.mvhd, duration)
	if err != nil {
		return nil, err
	}
	be.PutUint32(mvhd[len(mvhd)-4:], uint32(len(b.tracks)+1)) // next_track_ID
	parts[0] = mvhd
	return makeBox("moov", parts...), nil
}

// build 生成普通 MP4 的 trak，返回含偏移的播放时长。
func (t *indexTrack) build(id, movieScale uint32, audioDelay int) (_ box, presentation uint64, err error) {
	var duration uint64
	for _, s := range t.samples {
		duration += uint64(s.duration)
	}
	scaled, ok := scale(duration, uint64(movieScale), uint64(t.timescale), true)
	if !ok || scaled > math.MaxInt64 {
		return nil, 0, upstream.Invalid("MP4 时长溢出")
	}
	var delay uint64
	if delayed(t.trak, audioDelay) {
		delay = delayTicks(max(audioDelay, -audioDelay), movieScale)
	}
	mdia, err := child(t.trak, "mdia")
	if err != nil {
		return nil, 0, err
	}
	minf, err := child(mdia, "minf")
	if err != nil {
		return nil, 0, err
	}
	stsd, err := child(minf, "stbl", "stsd")
	if err != nil {
		return nil, 0, err
	}
	if minf, err = replace(minf, "stbl", t.sampleTable(stsd)); err != nil {
		return nil, 0, err
	}
	mdhd, err := child(mdia, "mdhd")
	if err != nil {
		return nil, 0, err
	}
	if mdhd, err = withDuration(mdhd, duration); err != nil {
		return nil, 0, err
	}
	if mdia, err = replace(mdia, "minf", minf); err != nil {
		return nil, 0, err
	}
	if mdia, err = replace(mdia, "mdhd", mdhd); err != nil {
		return nil, 0, err
	}
	trak, err := replace(t.trak, "mdia", mdia)
	if err != nil {
		return nil, 0, err
	}
	trak, blank, err := closeEdits(trak, t.movieScale, movieScale, scaled)
	if err != nil {
		return nil, 0, err
	}
	t.blank = int64(blank * 1000 / uint64(movieScale))
	presentation = blank + delay + scaled
	if delay != 0 {
		if trak, err = delayTrack(trak, delay, scaled); err != nil {
			return nil, 0, err
		}
	}
	tkhd, err := child(trak, "tkhd")
	if err != nil {
		return nil, 0, err
	}
	if tkhd, err = withDuration(tkhd, presentation); err != nil {
		return nil, 0, err
	}
	h, err := parseTimeHeader(tkhd)
	if err != nil {
		return nil, 0, err
	}
	be.PutUint32(tkhd[h.trackIDOffset:], id)
	trak, err = replace(trak, "tkhd", tkhd)
	return trak, presentation, err
}

// maxEditTicks 编辑列表时长的上限，换算成毫秒或累加时不会溢出。
const maxEditTicks = math.MaxInt64 / 2000

// closeEdits 补上编辑列表的时长，并换算成输出文件的时间刻度。DASH 用时长 0 表示不限，普通 MP4 会当成空内容；
// 媒体起点保持不变。只支持播放一段媒体，之前可以有空白，返回空白的总时长。
func closeEdits(trak box, from, to uint32, duration uint64) (_ box, blank uint64, err error) {
	children, err := parse(trak.body())
	if err != nil {
		return nil, 0, err
	}
	edts := find(children, "edts")
	if edts == nil {
		return trak, 0, nil
	}
	elst, err := child(edts, "elst")
	if err != nil {
		return nil, 0, err
	}
	edits, err := parseEdits(elst)
	if err != nil {
		return nil, 0, err
	}
	last := len(edits) - 1
	if last < 0 {
		return nil, 0, upstream.Invalid("编辑列表为空")
	}
	closed := append(box(nil), elst...)
	entries := closed.body()[8:]
	for i, e := range edits {
		if (e.time == -1) != (i < last) {
			return nil, 0, upstream.Invalid("不支持多段编辑列表")
		}
		length, ok := scale(e.duration, uint64(to), uint64(from), false)
		if e.duration == 0 && i == last {
			length = duration
		}
		if i < last {
			blank += length
		}
		entry := entries[i*len(entries)/len(edits):]
		switch version := closed.body()[0]; {
		case !ok || length > maxEditTicks || blank > maxEditTicks || version == 0 && length > math.MaxUint32:
			return nil, 0, upstream.Invalid("编辑列表时长溢出")
		case version == 0:
			be.PutUint32(entry, uint32(length))
		default:
			be.PutUint64(entry, length)
		}
	}
	if edts, err = replace(edts, "elst", closed); err != nil {
		return nil, 0, err
	}
	trak, err = replace(trak, "edts", edts)
	return trak, blank, err
}

// sampleTable 生成样本表，编码配置 stsd 原样保留，每个样本单独成块。
func (t *indexTrack) sampleTable(stsd box) box {
	count := uint32(len(t.samples))
	var durations, compositions runs
	stsz := be.AppendUint32(make([]byte, 8, 12+4*count), count)
	var sync []byte
	composed := false
	for i, s := range t.samples {
		durations.add(s.duration)
		compositions.add(uint32(s.composition))
		composed = composed || s.composition != 0
		stsz = be.AppendUint32(stsz, s.size)
		if s.sync {
			sync = be.AppendUint32(sync, uint32(i+1))
		}
	}
	parts := [][]byte{stsd, durations.box("stts", 0)}
	if composed {
		parts = append(parts, compositions.box("ctts", 1))
	}
	stsc := []byte{0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1}
	co64 := be.AppendUint32(make([]byte, 4, 8+8*count), count)
	parts = append(parts, makeBox("stsc", stsc), makeBox("stsz", stsz), makeBox("co64", co64, make([]byte, 8*count)))
	if len(sync) != int(count)*4 {
		parts = append(parts, makeBox("stss", make([]byte, 4), be.AppendUint32(nil, uint32(len(sync)/4)), sync))
	}
	return makeBox("stbl", parts...)
}

// runs 把连续相同的值合并成游程。
type runs []struct{ count, value uint32 }

func (r *runs) add(value uint32) {
	if n := len(*r) - 1; n >= 0 && (*r)[n].value == value {
		(*r)[n].count++
		return
	}
	*r = append(*r, struct{ count, value uint32 }{1, value})
}

func (r runs) box(kind string, version uint8) box {
	body := be.AppendUint32([]byte{version, 0, 0, 0}, uint32(len(r)))
	for _, run := range r {
		body = be.AppendUint32(body, run.count)
		body = be.AppendUint32(body, run.value)
	}
	return makeBox(kind, body)
}
