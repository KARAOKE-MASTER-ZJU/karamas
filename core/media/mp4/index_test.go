package mp4

import (
	"bytes"
	"errors"
	"math"
	"slices"
	"testing"

	"karamas/core/media/virtualfile"
	"karamas/core/upstream"
)

func TestWarmupUsesPrecedingKeyframeAndClampsToEnd(t *testing.T) {
	b := fixtureBuilder(t, false)
	// 第 0、1、2 秒依次为关键帧、非关键帧、关键帧。
	b.mustAdd(t, 0, fragment(0, 0x401, 3, 100, 0, 0x10000, 0))
	file, _ := b.build(t)
	start := int64(len(file.Prefix))
	for seconds, want := range map[int]int64{0: start, 1: start, 2: start + 6, math.MaxInt32: start + 6} {
		if got := file.WarmupRange(seconds); got != (upstream.Range{Start: want, End: file.Size}) {
			t.Errorf("%d 秒的预取范围为 %v", seconds, got)
		}
	}
}

func TestSourceTracksWithSameIDGetUniqueOutputIDs(t *testing.T) {
	b := fixtureBuilder(t, false)
	if err := b.addSource(1, fixtureMoov(false)); err != nil {
		t.Fatal(err)
	}
	for source := range 2 {
		b.mustAdd(t, source, fragment(0, 1, 3, 100))
	}
	file, moov := b.build(t)
	traks, err := childrenOf(moov, "trak")
	if err != nil || len(traks) != 2 {
		t.Fatalf("轨道数为 %d，错误=%v", len(traks), err)
	}
	for i, trak := range traks {
		if id, _, err := trackHeader(trak); err != nil || id != uint32(i+1) {
			t.Errorf("第 %d 条轨道的编号为 %d，错误=%v", i, id, err)
		}
	}
	if _, err := child(moov, "mvex"); err == nil {
		t.Error("普通 MP4 不应有 mvex")
	}
	if n := file.Size - int64(len(file.Prefix)); n != 18 {
		t.Errorf("媒体数据长度为 %d", n)
	}
}

func TestEveryPartialRangeMatchesFullFile(t *testing.T) {
	b := fixtureBuilder(t, false)
	if err := b.addSource(1, fixtureMoov(false)); err != nil {
		t.Fatal(err)
	}
	for source := range 2 {
		b.mustAdd(t, source, fragment(0, 1, 3, 100))
	}
	file, _ := b.build(t)
	sources := []string{"abcdefghi", "123456789"}
	render := func(start, end int64) []byte {
		parts, err := file.Plan(upstream.Range{Start: start, End: end})
		if err != nil {
			t.Fatal(err)
		}
		var out []byte
		for _, p := range parts {
			if p.Header {
				out = append(out, file.Prefix[p.Range.Start:p.Range.End]...)
			} else {
				out = append(out, sources[p.Source][p.Range.Start-200:p.Range.End-200]...)
			}
		}
		return out
	}
	full := append(slices.Clone(file.Prefix), "abc123def456ghi789"...)
	if !bytes.Equal(render(0, file.Size), full) {
		t.Fatal("完整内容不符")
	}
	for start := int64(len(file.Prefix)) - 5; start <= file.Size; start++ {
		for end := start; end <= file.Size; end++ {
			if !bytes.Equal(render(start, end), full[start:end]) {
				t.Errorf("范围 %d-%d 内容不符", start, end)
			}
		}
	}
	for _, r := range []upstream.Range{{Start: 0, End: file.Size + 1}, {Start: 10, End: 9}} {
		if _, err := file.Plan(r); err == nil {
			t.Errorf("范围 %v 应当报错", r)
		}
	}
}

func TestOpenEndedEditGetsDurationWithoutLosingEncoderDelay(t *testing.T) {
	b := fixtureBuilder(t, true)
	b.mustAdd(t, 0, fragment(0, 1, 3, 100))
	_, moov := b.build(t)
	edits, err := parseEdits(mustChild(t, moov, "trak", "edts", "elst"))
	if err != nil || !slices.Equal(edits, []edit{{3000, 100, normalRate}}) {
		t.Errorf("编辑列表为 %v，错误=%v", edits, err)
	}
}

// 编码器用开头的空白对齐音画，须计入时长；设置声音偏移时延长这段空白，部分播放器只识别一段。
func TestLeadingBlankEditDelaysTrack(t *testing.T) {
	b := fixtureBuilder(t, true)
	b.mustAdd(t, 0, fragment(0, 1, 3, 100))
	track := b.tracks[0]
	track.movieScale = 500
	blank := uint32(math.MaxUint32) // 媒体时间 -1
	edts := makeBox("edts", makeBox("elst", ints(0, 2, 10, blank, normalRate, 0, 100, normalRate)))
	trak, err := replace(track.trak, "edts", edts)
	if err != nil {
		t.Fatal(err)
	}
	track.trak = trak
	file, moov := b.build(t)
	edits, err := parseEdits(mustChild(t, moov, "trak", "edts", "elst"))
	if err != nil || !slices.Equal(edits, []edit{{20, -1, normalRate}, {3000, 100, normalRate}}) {
		t.Errorf("编辑列表为 %v，错误=%v", edits, err)
	}
	for _, path := range [][]string{{"mvhd"}, {"trak", "tkhd"}} {
		if h, err := parseTimeHeader(mustChild(t, moov, path...)); err != nil || h.duration != 3020 {
			t.Errorf("%v 的时长为 %d，错误=%v", path, h.duration, err)
		}
	}
	if got := file.SeekPoints[0].Milliseconds; got != 20 {
		t.Errorf("首个关键帧在 %d 毫秒", got)
	}

	delayed, err := delayTrack(mustChild(t, moov, "trak"), 50, 3000)
	if err != nil {
		t.Fatal(err)
	}
	edits, err = parseEdits(mustChild(t, delayed, "edts", "elst"))
	if err != nil || !slices.Equal(edits, []edit{{70, -1, normalRate}, {3000, 100, normalRate}}) {
		t.Errorf("加入偏移后的编辑列表为 %v，错误=%v", edits, err)
	}
}

func TestSignedCompositionOffsetsAndSampleFlagsArePreserved(t *testing.T) {
	b := fixtureBuilder(t, false)
	negative := uint32(math.MaxUint32 - 19) // -20
	b.mustAdd(t, 0, fragment(0, 0x01000f01, 2, 100, 700, 5, 0, negative, 800, 6, 0x10000, 30))
	file, moov := b.build(t)
	stbl := mustChild(t, moov, "trak", "mdia", "minf", "stbl")
	for kind, want := range map[string][]byte{
		"ctts": ints(0x01000000, 2, 1, negative, 1, 30),
		"stts": ints(0, 2, 1, 700, 1, 800),
		"stss": ints(0, 1, 1),
	} {
		if got := mustChild(t, stbl, kind).body(); !bytes.Equal(got, want) {
			t.Errorf("%s 为 %x", kind, got)
		}
	}
	parts, err := file.Plan(upstream.Range{Start: int64(len(file.Prefix)), End: file.Size})
	if err != nil || !slices.Equal(parts, []virtualfile.Part{{Range: upstream.Range{Start: 200, End: 211}}}) {
		t.Errorf("读取计划为 %v，错误=%v", parts, err)
	}
}

func TestTruncatedBoxesAndDiscontinuousTimelineFail(t *testing.T) {
	good := fragment(0, 1, 3, 100)
	for end := range good.Moof {
		cut := *good
		cut.Moof = good.Moof[:end]
		if err := fixtureBuilder(t, false).addFragment(0, &cut); !errors.Is(err, upstream.ErrInvalid) {
			t.Errorf("截断到 %d 字节时返回 %v", end, err)
		}
	}
	if err := fixtureBuilder(t, false).addFragment(0, fragment(5000, 1, 3, 100)); err == nil {
		t.Error("时间轴不连续应当报错")
	}
	if _, err := parseTimeHeader(makeBox("mdhd")); err == nil {
		t.Error("空的 mdhd 应当报错")
	}
}

func TestSamplesStayInsideTheirOwnPayload(t *testing.T) {
	for media, ok := range map[upstream.Range]bool{{Start: 200, End: 209}: true, {Start: 201, End: 209}: false, {Start: 200, End: 208}: false} {
		f := fragment(0, 1, 3, 100)
		f.Media = media
		if err := fixtureBuilder(t, false).addFragment(0, f); (err == nil) != ok {
			t.Errorf("媒体范围 %v 返回 %v", media, err)
		}
	}
	b := fixtureBuilder(t, false)
	b.mustAdd(t, 0, fragment(0, 1, 3, 100))
	for size, ok := range map[int64]bool{209: true, 208: false} {
		if _, err := b.finish([]virtualfile.Source{{Size: size}}); (err == nil) != ok {
			t.Errorf("源文件长度 %d 返回 %v", size, err)
		}
	}
	if _, err := b.finish(nil); err == nil {
		t.Error("缺少来源应当报错")
	}
}

func sidx(version uint8, first uint32, sizes ...uint32) []byte {
	body := ints(uint32(version)<<24, 1, 1000)
	if version == 0 {
		body = append(body, ints(0, first)...)
	} else {
		body = append(body, ints(0, 0, 0, first)...)
	}
	body = append(body, ints(uint32(len(sizes)))...)
	for _, size := range sizes {
		body = append(body, ints(size, 5000, 0x90000000)...)
	}
	return makeBox("sidx", body)
}

func TestSegmentOffsetsIncludeIndexPositionAndFirstOffset(t *testing.T) {
	for version := range uint8(2) {
		data := sidx(version, 20, 100, 200)
		first := 100 + int64(len(data)) + 20
		index, err := ParseIndex(data, 100, first+300)
		if err != nil {
			t.Fatal(err)
		}
		want := []Segment{{upstream.Range{Start: first, End: first + 100}, 5000}, {upstream.Range{Start: first + 100, End: first + 300}, 5000}}
		if !slices.Equal(index.Segments, want) || index.Seconds(want[0]) != 5 {
			t.Errorf("版本 %d 的分片为 %v", version, index.Segments)
		}
		if _, err := ParseIndex(data, 100, first+299); err == nil {
			t.Error("分片超出源文件应当报错")
		}
	}
}

func TestNestedAndTruncatedIndexesAreRejected(t *testing.T) {
	if _, err := ParseIndex(sidx(0, 0, 0x80000064), 0, 10000); err == nil {
		t.Error("多级索引应当报错")
	}
	data := sidx(0, 0, 100)
	for end := range data {
		if _, err := ParseIndex(data[:end], 0, 10000); err == nil {
			t.Errorf("截断到 %d 字节应当报错", end)
		}
	}
}
