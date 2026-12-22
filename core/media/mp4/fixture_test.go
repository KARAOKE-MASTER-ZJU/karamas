package mp4

import (
	"testing"

	"karamas/core/media/virtualfile"
	"karamas/core/upstream"
)

func ints(values ...uint32) []byte {
	var out []byte
	for _, v := range values {
		out = be.AppendUint32(out, v)
	}
	return out
}

// fixtureMoov 单轨 fMP4 的 moov，时间刻度为 1000。withEdit 加上时长不限、从 100 开始的编辑列表。
func fixtureMoov(withEdit bool) []byte {
	mediaHeader := make([]byte, 100)
	be.PutUint32(mediaHeader[12:], 1000)
	trackHeader := make([]byte, 84)
	be.PutUint32(trackHeader[12:], 1)
	trak := [][]byte{makeBox("tkhd", trackHeader)}
	if withEdit {
		trak = append(trak, makeBox("edts", makeBox("elst", ints(0, 1, 0, 100, normalRate))))
	}
	trak = append(trak, makeBox("mdia", makeBox("mdhd", mediaHeader), makeBox("minf", makeBox("stbl", makeBox("stsd", ints(0, 0))))))
	return makeBox("moov", makeBox("mvhd", mediaHeader), makeBox("trak", trak...), makeBox("mvex", makeBox("trex", ints(0, 1, 1, 1000, 3, 0))))
}

// fragment 生成位于 100、样本从 200 开始的分片。
func fragment(time uint32, trun ...uint32) *Fragment {
	moof := makeBox("moof", makeBox("traf", makeBox("tfhd", ints(0x20000, 1)), makeBox("tfdt", ints(0, time)), makeBox("trun", ints(trun...))))
	return &Fragment{Offset: 100, Moof: moof, Media: upstream.Range{Start: 200, End: 1000}}
}

func fixtureBuilder(t *testing.T, withEdit bool) *builder {
	t.Helper()
	b := &builder{ftyp: makeBox("ftyp", []byte("isom\x00\x00\x00\x00isommp41"))}
	if err := b.addSource(0, fixtureMoov(withEdit)); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *builder) mustAdd(t *testing.T, source int, f *Fragment) {
	t.Helper()
	if err := b.addFragment(source, f); err != nil {
		t.Fatal(err)
	}
}

// build 生成文件并返回其中的 moov；各来源长度都是 1000。
func (b *builder) build(t *testing.T) (*virtualfile.File, box) {
	t.Helper()
	sources := make([]virtualfile.Source, b.tracks[len(b.tracks)-1].source+1)
	for i := range sources {
		sources[i].Size = 1000
	}
	file, err := b.finish(sources)
	if err != nil {
		t.Fatal(err)
	}
	root, err := parse(file.Prefix[:len(file.Prefix)-16])
	if err != nil {
		t.Fatal(err)
	}
	return file, find(root, "moov")
}

func mustChild(t *testing.T, b box, path ...string) box {
	t.Helper()
	c, err := child(b, path...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
