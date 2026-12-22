package hls

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/iotest"
	"time"

	"karamas/core/media/cache"
	"karamas/core/media/virtualfile"
	"karamas/core/model"
	"karamas/core/upstream"
)

// 取自实际分片的 PAT、PMT、音频和带 PCR 的视频包头，剩余负载用填充字节代替。
func tsPacket(t *testing.T, header string) []byte {
	t.Helper()
	b, err := hex.DecodeString(header)
	if err != nil {
		t.Fatal(err)
	}
	return append(b, bytes.Repeat([]byte{0xff}, PacketSize-len(b))...)
}

func patPacket(t *testing.T) []byte {
	return tsPacket(t, "474000100000b00d0001c100000001f0002ab104b2")
}

func pmtPacket(t *testing.T) []byte {
	return tsPacket(t, "475000100002b0170001c10000e100f0001be100f0000fe101f0002f44b99b")
}

func audioPacket(t *testing.T) []byte {
	return tsPacket(t, "474101300140000001c00182808005210007d861")
}

func videoPacket(t *testing.T) []byte {
	return tsPacket(t, "4741003007500000fc317e00000001e0000080c00a3100092905110007f0c5")
}

func mustTSDelay(t *testing.T, milliseconds int) *TSDelay {
	t.Helper()
	d, err := newTSDelay(slices.Concat(audioPacket(t), patPacket(t), pmtPacket(t), videoPacket(t)), milliseconds)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func mustRewrite(t *testing.T, d *TSDelay, data []byte) []byte {
	t.Helper()
	out := bytes.Clone(data)
	if err := d.rewrite(out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDelayChangesOnlyTargetTimestamps(t *testing.T) {
	original := slices.Concat(audioPacket(t), patPacket(t), pmtPacket(t), videoPacket(t))
	late := bytes.Clone(original)
	// 音频 PTS 126000 → 171000。
	copy(late[15:], []byte{0x21, 0, 11, 0x37, 0xf1})
	if got := mustRewrite(t, mustTSDelay(t, 500), original); !bytes.Equal(got, late) {
		t.Errorf("延后声音：\n%x", got)
	}
	early := bytes.Clone(original)
	// 视频 PTS 136322 → 181322，DTS 129122 → 174122。自适应字段内的 PCR 保持原样。
	copy(early[3*PacketSize+21:], []byte{0x31, 0, 11, 0x88, 0x95, 0x11, 0, 11, 0x50, 0x55})
	if got := mustRewrite(t, mustTSDelay(t, -500), original); !bytes.Equal(got, early) {
		t.Errorf("延后画面：\n%x", got)
	}
}

func TestTimestampsWrapAt33Bits(t *testing.T) {
	packet := videoPacket(t)
	copy(packet[21:], []byte{0x3f, 255, 255, 255, 255, 0x1f, 255, 255, 255, 255})
	// 2^33 - 1 + 45000 → 44999。
	want := []byte{0x31, 0, 3, 0x5f, 0x8f, 0x11, 0, 3, 0x5f, 0x8f}
	if got := mustRewrite(t, mustTSDelay(t, -500), packet)[21:31]; !bytes.Equal(got, want) {
		t.Errorf("got %x", got)
	}
}

func TestDamagedPacketsAreNotPartiallyPatched(t *testing.T) {
	split := videoPacket(t)
	split[4] = 171
	copy(split[176:], videoPacket(t)[12:24])
	badDTS := videoPacket(t)
	badDTS[30] &^= 1
	badAdaptation := videoPacket(t)
	badAdaptation[4] = 255
	continuation := videoPacket(t)
	continuation[1] &^= 0x40
	badSync := videoPacket(t)
	badSync[0] = 0
	original := slices.Concat(split, badDTS, badAdaptation, continuation, badSync)
	if got := mustRewrite(t, mustTSDelay(t, -500), original); !bytes.Equal(got, original) {
		t.Errorf("异常包被改写：\n%x", got)
	}
}

func TestChangedAudioTrackIsRejected(t *testing.T) {
	// 同一个节目把音频从 0x101 切换到 0x117，表的校验码有效。
	changed := tsPacket(t, "475000100002b0170001c10000e100f0001be100f0000fe117f000361d9af9")
	next := slices.Concat(patPacket(t), changed, audioPacket(t))
	d := mustTSDelay(t, 500)
	if err := d.checkPrefix(next); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("checkPrefix 应报告换轨：%v", err)
	}
	if err := d.rewrite(audioPacket(t)); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("换轨后不应继续改写：%v", err)
	}
	if err := mustTSDelay(t, 500).rewrite(next); !errors.Is(err, upstream.ErrInvalid) {
		t.Errorf("rewrite 应报告换轨：%v", err)
	}

	// 新会话按自己的节目表选择音轨。
	d, err := newTSDelay(slices.Concat(patPacket(t), changed), 500)
	if err != nil {
		t.Fatal(err)
	}
	other := audioPacket(t)
	other[2] = 0x17
	got := mustRewrite(t, d, slices.Concat(audioPacket(t), other))
	if !bytes.Equal(got[:PacketSize], audioPacket(t)) || !bytes.Equal(got[PacketSize+15:PacketSize+20], []byte{0x21, 0, 11, 0x37, 0xf1}) {
		t.Errorf("应只改写 0x117：\n%x", got)
	}
}

// 播放器可以从时间戳中间开始读取，也可以跨越分片，结果须与完整改写后再截取一致。
func TestPartialReadsMatchFullOutput(t *testing.T) {
	if err := cache.SetRoot(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	segments := map[string][]byte{
		"/a.ts": slices.Concat(patPacket(t), pmtPacket(t), videoPacket(t)),
		"/b.ts": slices.Concat(audioPacket(t), patPacket(t), pmtPacket(t), videoPacket(t)),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(segments[r.URL.Path]))
	}))
	defer server.Close()
	vod, err := ParseVOD(parseURL(t, server.URL+"/index.m3u8"), "#EXTM3U\n#EXTINF:4,\na.ts\n#EXTINF:5,\nb.ts\n#EXT-X-ENDLIST\n", server.URL, model.P720)
	if err != nil {
		t.Fatal(err)
	}
	file, aligned, err := ConcatTS(t.Context(), vod)
	if err != nil || !aligned {
		t.Fatalf("aligned = %t, err = %v", aligned, err)
	}
	song, err := cache.New(file.Sources, vod.Referer)
	if err != nil {
		t.Fatal(err)
	}
	defer song.Close()
	split := int64(len(segments["/a.ts"]))
	for _, milliseconds := range []int{500, -500} {
		d, err := NewCachedTSDelay(t.Context(), song, milliseconds)
		if err != nil {
			t.Fatal(err)
		}
		full := mustRewrite(t, d, slices.Concat(segments["/a.ts"], segments["/b.ts"]))
		for _, r := range []upstream.Range{
			{Start: split - PacketSize + 23, End: split + 17},
			{Start: split + 17, End: split + 19},
			{Start: split - PacketSize + 25, End: split - PacketSize + 28},
			{Start: 0, End: file.Size},
		} {
			parts, err := file.Plan(r)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]byte, r.Len())
			var spans []cache.Span
			rest := got
			for _, part := range parts {
				n := part.Range.Len()
				spans = append(spans, cache.Span{Source: part.Source, Offset: part.Range.Start, Data: rest[:n]})
				rest = rest[n:]
			}
			if err := d.Read(t.Context(), song, spans...); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, full[r.Start:r.End]) {
				t.Errorf("%d ms，%d-%d 的内容与完整改写不一致", milliseconds, r.Start, r.End)
			}
		}

		// HTTP 数据块和包边界无关，流式改写也须得到相同结果。
		stream, err := d.Stream(iotest.OneByteReader(bytes.NewReader(segments["/b.ts"])))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(stream); err != nil || !bytes.Equal(got, full[split:]) {
			t.Errorf("%d ms，流式改写不一致：%v", milliseconds, err)
		}
	}
}

func recording(t *testing.T) *virtualfile.File {
	t.Helper()
	vod, err := ParseVOD(parseURL(t, "https://cdn.example/songs/index.m3u8"),
		"#EXTM3U\n#EXTINF:2.75,\na.ts?sig=1\n#EXTINF:1.25,\nb.ts\n#EXTINF:5.5,\nc.ts\n#EXT-X-ENDLIST\n", "https://cdn.example/", model.P720)
	if err != nil {
		t.Fatal(err)
	}
	if vod.Seconds() != 9 {
		t.Errorf("时长 = %d", vod.Seconds())
	}
	return concat(vod.Segments, []int64{376, 188, 564})
}

func TestConcatenatedRangeUsesOffsetsWithinEachSegment(t *testing.T) {
	file := recording(t)
	if file.MIME != "video/mp2t" || file.Size != 1128 {
		t.Errorf("MIME = %s, Size = %d", file.MIME, file.Size)
	}
	got, err := file.Plan(upstream.Range{Start: 370, End: 571})
	want := []virtualfile.Part{
		{Source: 0, Range: upstream.Range{Start: 370, End: 376}},
		{Source: 1, Range: upstream.Range{Start: 0, End: 188}},
		{Source: 2, Range: upstream.Range{Start: 0, End: 7}},
	}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("got %v, err = %v", got, err)
	}
}

func TestSeekStartsInSegmentContainingTarget(t *testing.T) {
	file := recording(t)
	// 不能先把每段时长取整，否则第 2 秒和第 3 秒都会错位。
	for seconds, offset := range map[int]int64{0: 0, 2: 0, 3: 376, 4: 564, 9: 564} {
		if got := file.WarmupRange(seconds).Start; got != offset {
			t.Errorf("%d 秒从 %d 开始，应为 %d", seconds, got, offset)
		}
	}
}
