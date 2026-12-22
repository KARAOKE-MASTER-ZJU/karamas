package hls

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// 播放器只访问当前会话，清单中的相对地址、属性里的地址和上游签名都不能丢失。
func TestPlaylistsKeepSignedResourcesInsideSession(t *testing.T) {
	base := parseURL(t, "https://cdn.example/live/channel/index.m3u8?auth=manifest")
	text := "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"../key?sig=key\"\n#EXT-X-MAP:URI=\"init.mp4?sig=init\"\n" +
		"#EXTINF:4,\npart.ts?sig=segment\n#EXT-X-STREAM-INF:BANDWIDTH=1000\n../variant/playlist?sig=variant\n"
	p := &Proxy{live: base, first: 1, ids: make(map[string]uint64)}
	output, err := p.rewrite(text, base)
	if err != nil {
		t.Fatal(err)
	}
	want := "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"resource-1.bin\"\n#EXT-X-MAP:URI=\"resource-2.mp4\"\n" +
		"#EXTINF:4,\nresource-3.ts\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nresource-4.m3u8\n"
	if output != want {
		t.Errorf("清单：\n%s", output)
	}
	if again, err := p.rewrite(text, base); err != nil || again != output {
		t.Errorf("刷新后同一地址应沿用编号：\n%s", again)
	}
	for name, url := range map[string]string{
		"resource-1.bin": "https://cdn.example/live/key?sig=key",
		"resource-2.mp4": "https://cdn.example/live/channel/init.mp4?sig=init",
		"resource-3.ts":  "https://cdn.example/live/channel/part.ts?sig=segment",
	} {
		if r, err := p.Resource(t.Context(), name); err != nil || r.URL.String() != url {
			t.Errorf("%s = %v, err = %v", name, r, err)
		}
	}
	for _, name := range []string{"resource-0.ts", "resource-5.ts", "resource-1", "resource-x.ts", "other"} {
		if _, err := p.Resource(t.Context(), name); !errors.Is(err, ErrExpired) {
			t.Errorf("%s：err = %v", name, err)
		}
	}
}

// 直播只保留最近的资源，点播回到开头时仍要能访问全部分片。
func TestOnlyLiveProxyDropsOldResources(t *testing.T) {
	base := parseURL(t, "https://cdn.example/index.m3u8")
	for _, live := range []bool{true, false} {
		p := &Proxy{first: 1, ids: make(map[string]uint64)}
		if live {
			p.live = base
		}
		var text strings.Builder
		for i := range maxLiveEntries + 1 {
			fmt.Fprintf(&text, "part-%d.ts\n", i)
		}
		if _, err := p.rewrite(text.String(), base); err != nil {
			t.Fatal(err)
		}
		if _, ok := p.lookup("resource-1.ts"); ok == live {
			t.Errorf("live = %t，首个资源存在 = %t", live, ok)
		}
		if _, ok := p.lookup("resource-2.ts"); !ok {
			t.Errorf("live = %t，仍在窗口内的资源丢失", live)
		}
	}
}
