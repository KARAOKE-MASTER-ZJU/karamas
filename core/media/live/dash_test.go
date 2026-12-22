package live

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"karamas/core/media/hls"
	"karamas/core/media/mp4"
	"karamas/core/model"
	"karamas/core/parallel"
	"karamas/core/upstream"
)

// mpd 生成两档 H.264、一档 HEVC 和一条 AAC 的动态清单，timeline 为两种轨道共用的时间轴。
func mpd(timeline string) string {
	return `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:cenc="urn:mpeg:cenc:2013" type="dynamic">
 <BaseURL> media/ </BaseURL>
 <Period id="p1">
  <AdaptationSet mimeType="video/mp4">
   <ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc" cenc:default_KID="00112233-4455-6677-8899-aabbccddeeff"/>
   <SegmentTemplate timescale="1000" startNumber="7" initialization="$RepresentationID$/init.mp4" media="$RepresentationID$/$Number$-$Time$.m4s?sig=a">
    <SegmentTimeline>` + timeline + `</SegmentTimeline>
   </SegmentTemplate>
   <Representation id="v1080" codecs="avc1.640028" height="1080" bandwidth="4000000"/>
   <Representation id="v720" codecs="avc1.64001f" height="720" bandwidth="2000000"/>
   <Representation id="h720" codecs="hvc1.1.6.L93.B0" height="720" bandwidth="1000000"/>
  </AdaptationSet>
  <AdaptationSet contentType="audio">
   <SegmentTemplate timescale="1000" startNumber="7" initialization="a/init.mp4" media="a/$Number$.m4s">
    <SegmentTimeline>` + timeline + `</SegmentTimeline>
   </SegmentTemplate>
   <Representation id="a" codecs="mp4a.40.2" bandwidth="128000"/>
  </AdaptationSet>
 </Period>
</MPD>`
}

func mustManifest(t *testing.T, base, timeline string, quality model.Quality) *manifest {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	m, err := parseManifest([]byte(mpd(timeline)), u, quality)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestManifestExpandsTimelineForChosenTrack(t *testing.T) {
	m := mustManifest(t, "https://cdn.example/room/index.mpd", `<S t="100" d="2000" r="1"/><S d="1500"/><S t="9000" d="2000"/>`, model.P720)
	video := m.tracks[0]
	if video.init.String() != "https://cdn.example/room/media/v720/init.mp4" || video.height != 720 {
		t.Errorf("选中了 %s，高度 %d", video.init, video.height)
	}
	if want := (Key{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}); video.kid != want {
		t.Errorf("KID = %x", video.kid)
	}
	// 省略 t 时接着上一片，给出 t 时允许时间轴跳变，编号始终连续。
	for i, want := range []string{"7-100", "8-2100", "9-4100", "10-9000"} {
		if got := video.segments[i].url.String(); got != "https://cdn.example/room/media/v720/"+want+".m4s?sig=a" {
			t.Errorf("第 %d 片 = %s", i, got)
		}
	}
	if len(video.segments) != 4 || video.last() != 10 {
		t.Errorf("共 %d 片，最后编号 %d", len(video.segments), video.last())
	}
	// 低于所有档位时选择最接近的一档。
	if got := mustManifest(t, "https://cdn.example/index.mpd", `<S d="1"/>`, model.P360).tracks[0].height; got != 720 {
		t.Errorf("360P 应选用 720P，实际为 %d", got)
	}
}

func TestInvalidManifestsAreRejected(t *testing.T) {
	valid := mpd(`<S d="2000"/>`)
	base := &url.URL{Scheme: "https", Host: "cdn.example"}
	for name, text := range map[string]string{
		"点播":       strings.Replace(valid, `type="dynamic"`, `type="static"`, 1),
		"多 Period": strings.Replace(valid, "</Period>", "</Period><Period/>", 1),
		"未知模板变量":   strings.Replace(valid, "$Number$", "$SubNumber$", 1),
		"没有 AAC":   strings.Replace(valid, "mp4a.40.2", "ec-3", 1),
		"时长为零":     mpd(`<S d="0"/>`),
		"时间轴过长":    mpd(`<S d="1" r="4095"/><S d="1"/>`),
		"不是 XML":   "<html",
	} {
		if _, err := parseManifest([]byte(text), base, model.P720); !errors.Is(err, upstream.ErrInvalid) {
			t.Errorf("%s：err = %v", name, err)
		}
	}
}

// 播放器已经拿到初始化段，刷新后只能向后追加分片。
func TestRefreshRequiresContinuousTimeline(t *testing.T) {
	timeline := func(n int) string { return fmt.Sprintf(`<S t="0" d="2000" r="%d"/>`, n-1) }
	var current string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, current) }))
	defer server.Close()
	manifestURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	d := &dash{source: &Source{Manifest: manifestURL}, requested: model.P720, refresh: parallel.NewGate()}
	first := mustManifest(t, server.URL, timeline(12), model.P720)
	first.refreshed = time.Time{}
	d.current.Store(first)

	for name, text := range map[string]string{
		"倒退":     mpd(timeline(11)),
		"更换初始化段": strings.Replace(mpd(timeline(13)), "/init.mp4", "/init2.mp4", 1),
		"更换密钥":   strings.Replace(mpd(timeline(13)), "00112233", "10112233", 1),
		"更换时间基":  strings.ReplaceAll(mpd(timeline(13)), `timescale="1000"`, `timescale="2000"`),
	} {
		current = text
		if _, err := d.Resource(t.Context(), "video.m3u8"); !errors.Is(err, upstream.ErrInvalid) {
			t.Errorf("%s：err = %v", name, err)
		}
	}
	current = mpd(timeline(13))
	r, err := d.Resource(t.Context(), "video.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	// 只列出最近的分片，编号与上游一致，播放器据此接续。
	if !strings.Contains(r.Playlist, "#EXT-X-MEDIA-SEQUENCE:10\n") || !strings.HasSuffix(r.Playlist, "#EXTINF:2.000000,\nvideo-19.m4s\n") {
		t.Errorf("清单：\n%s", r.Playlist)
	}
	for _, name := range []string{"video-20.m4s", "video-x.m4s", "video-.m4s", "other"} {
		if _, err := d.Resource(t.Context(), name); !errors.Is(err, hls.ErrExpired) {
			t.Errorf("%s：err = %v", name, err)
		}
	}
	if len(d.cache) != 0 {
		t.Errorf("失败的请求留下了 %d 项缓存", len(d.cache))
	}
}

// 分片滚出清单后，设备仍可能分段读取或重试；占用的内存须有上限。
func TestSegmentCacheIsBounded(t *testing.T) {
	d := &dash{tracks: [2]*mp4.Track{}}
	for n := range int64(5) {
		c := d.entry(segmentKey{0, n})
		c.data = make([]byte, cacheBytes/4)
		d.trim(c)
	}
	if len(d.cache) != 4 || d.cache[0].number != 1 {
		t.Fatalf("保留了 %d 项", len(d.cache))
	}
	if data, err := d.segment(t.Context(), segmentKey{0, 4}); err != nil || len(data) != cacheBytes/4 {
		t.Errorf("最近的分片应来自缓存：%v", err)
	}
}
