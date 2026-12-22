package hls

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"karamas/core/model"
)

func parseURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestOnlyEndlistTagMarksFinitePlaylist(t *testing.T) {
	live := "#EXTM3U\n#EXTINF:4,title #EXT-X-ENDLIST\npart.ts\n"
	if IsVOD(live) {
		t.Error("标题里的 ENDLIST 不是标签")
	}
	if !IsVOD(live + "#EXT-X-ENDLIST\r\n") {
		t.Error("没有识别 ENDLIST 标签")
	}
}

func TestMasterSelectionKeepsExternalAudioWithSelectedVariant(t *testing.T) {
	master := "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",URI=\"audio.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,AUDIO=\"audio\"\nhigh.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720,AUDIO=\"audio\"\nmid.m3u8?sig=a+b\n"
	selected, err := SelectVariant(master, model.P720)
	if err != nil {
		t.Fatal(err)
	}
	if selected.URI != "mid.m3u8?sig=a+b" {
		t.Errorf("选中了 %s", selected.URI)
	}
	if !strings.Contains(selected.Master, "audio.m3u8") || strings.Contains(selected.Master, "high.m3u8") {
		t.Errorf("主清单应只保留所选档位和独立音轨：\n%s", selected.Master)
	}
}

// 加密、独立初始化和时间轴跳变都依赖 HLS 标签，不能只发送分片内容；时间轴跳变的 TS 仍可调整声音偏移。
func TestPlaylistsRequiringHLSAreNotConcatenated(t *testing.T) {
	u := parseURL(t, "https://cdn.example/vod/index.m3u8")
	for _, test := range []struct {
		tag, segment string
		firstTS      bool
	}{
		{"#EXT-X-KEY:METHOD=AES-128,URI=\"key\"", "a.ts", false},
		{"#EXT-X-MAP:URI=\"init.mp4\"", "a.ts", false},
		{"#EXT-X-DISCONTINUITY", "a.ts", true},
		{"#EXT-X-BYTERANGE:188@0", "a.ts", false},
		{"", "a.m4s", false},
	} {
		text := "#EXTM3U\n" + test.tag + "\n#EXTINF:5,\n" + test.segment + "\n#EXT-X-ENDLIST\n"
		vod, err := ParseVOD(u, text, "https://cdn.example/", model.P720)
		if err != nil {
			t.Fatal(err)
		}
		if vod.Segments != nil || (vod.FirstTS != nil) != test.firstTS {
			t.Errorf("%s %s：分片=%v，首片=%v", test.tag, test.segment, vod.Segments, vod.FirstTS)
		}
		if vod.Duration != 5*time.Second {
			t.Errorf("时长为 %v", vod.Duration)
		}
	}
}
