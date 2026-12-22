package dlna

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"karamas/core/cast"
	"karamas/core/media/server"
	"karamas/core/model"
	"karamas/core/settings"
	"karamas/core/xmltree"
)

// fakeTV 记录收到的命令；reject 返回 true 时拒绝该地址。
type fakeTV struct {
	mu      sync.Mutex
	actions []string
	uri     string
	reject  func(uri string) bool
}

func (tv *fakeTV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
	tv.mu.Lock()
	defer tv.mu.Unlock()
	tv.actions = append(tv.actions, action)
	if action == "SetAVTransportURI" {
		root, err := xmltree.Parse(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		tv.uri = root.Find("CurrentURI").Text()
		if tv.reject != nil && tv.reject(tv.uri) {
			http.Error(w, "", http.StatusInternalServerError)
			return
		}
	}
	soapOK(w, action, "")
}

func (tv *fakeTV) take() (actions []string, uri string) {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	actions, tv.actions = tv.actions, nil
	return actions, tv.uri
}

func newTestCaster(t *testing.T, tv *fakeTV) (*caster, *settings.DLNA) {
	t.Helper()
	serveDevice(t, tv.ServeHTTP)
	options := settings.NewDLNA()
	srv, err := server.StartDiagnostic(netip.MustParseAddr("127.0.0.1"), options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	return NewCaster(renderer(t), srv, options, model.Choice{Quality: model.P720, Format: model.MP4}, func() {}).(*caster), options
}

// media 提供一个普通 MP4、一个 HLS 点播和一个不结束的 HLS 直播，/slow 开头的地址等到请求取消。
func media(t *testing.T, slow chan<- struct{}) string {
	t.Helper()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/slow"):
			slow <- struct{}{}
			<-r.Context().Done()
		case r.URL.Path == "/song.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:5\n#EXTINF:5,\n0.ts\n#EXT-X-ENDLIST\n")
		case r.URL.Path == "/live.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:5\n#EXTINF:5,\n0.ts\n")
		case strings.HasSuffix(r.URL.Path, ".ts"):
			w.Header().Set("Content-Type", "video/mp2t")
			w.Write(make([]byte, 188))
		default:
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader("\x00\x00\x00\x18ftypisom"))
		}
	}))
	t.Cleanup(origin.Close)
	return origin.URL
}

var loading = []string{"Stop", "SetAVTransportURI", "Play"}

func TestProxiedSongIsFetchedFromThisHost(t *testing.T) {
	tv := &fakeTV{}
	c, _ := newTestCaster(t, tv)
	origin := media(t, nil)
	if err := c.PlaySong(t.Context(), origin+"/song.mp4?token=1"); err != nil {
		t.Fatal(err)
	}
	actions, uri := tv.take()
	if !slices.Equal(actions, loading) || strings.Contains(uri, origin) || !strings.HasSuffix(uri, ".mp4") {
		t.Fatalf("命令 = %v，地址 = %s", actions, uri)
	}
	resp, err := http.Get(uri)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "ftyp") {
		t.Fatalf("状态 = %d，内容 = %q", resp.StatusCode, body)
	}
	if s, ok := c.Snapshot(); !ok || !s.Playing {
		t.Errorf("快照 = %+v, %t", s, ok)
	}

	if err := c.Seek(t.Context(), 42); err != nil {
		t.Fatal(err)
	}
	if s, _ := c.Snapshot(); s.Progress.Current != 42 {
		t.Errorf("定位后进度 = %d", s.Progress.Current)
	}
	c.Close()
	if resp, err := http.Get(uri); err != nil || resp.StatusCode != http.StatusGone {
		t.Errorf("关闭后旧地址仍可用：%v, %v", resp, err)
	}
}

// 直连时签名地址必须原样交给设备，本机不参与，也就不判断设备有没有来取。
func TestDirectSongKeepsSignedURL(t *testing.T) {
	tv := &fakeTV{}
	c, options := newTestCaster(t, tv)
	options.SetDirect(true)
	const song = "https://cdn.example/video.mp4?token=a%2Bb&expires=42"
	if err := c.PlaySong(t.Context(), song); err != nil {
		t.Fatal(err)
	}
	if actions, uri := tv.take(); !slices.Equal(actions, loading) || uri != song {
		t.Fatalf("命令 = %v，地址 = %s", actions, uri)
	}
	if _, ok := c.AudioDelay(); ok {
		t.Error("设备直连时不能调整声音偏移")
	}
	if err := c.Seek(t.Context(), 7); err != nil {
		t.Errorf("直连时应能定位：%v", err)
	}
}

// 设备拒绝一种取源方式后换用这首歌的其他方式，保存的偏好不变。
func TestRejectedFormatFallsBack(t *testing.T) {
	tv := &fakeTV{reject: func(uri string) bool { return strings.HasSuffix(uri, ".ts") }}
	c, options := newTestCaster(t, tv)
	options.SetHLS(true)
	preferred := model.Choice{Quality: model.P720, Format: model.TS}
	c.preferred = preferred
	if err := c.PlaySong(t.Context(), media(t, nil)+"/song.m3u8"); err != nil {
		t.Fatal(err)
	}
	if _, uri := tv.take(); !strings.HasSuffix(uri, "/master.m3u8") {
		t.Errorf("地址 = %s", uri)
	}
	if format, ok := c.Format(); !ok || format != model.HLS || c.preferred != preferred {
		t.Errorf("实际 = %s, %t，偏好 = %v", format, ok, c.preferred)
	}

	tv.reject = func(string) bool { return true }
	if err := c.PlaySong(t.Context(), media(t, nil)+"/song.m3u8"); err == nil || !strings.Contains(err.Error(), "设置媒体地址失败") {
		t.Errorf("全部拒绝时 err = %v", err)
	}
	if _, ok := c.Snapshot(); ok {
		t.Error("加载失败后不应有播放快照")
	}
}

// 换歌后，前一首即使还在准备，也不能再向设备发送命令。
func TestSupersededSongSendsNothing(t *testing.T) {
	tv := &fakeTV{}
	c, _ := newTestCaster(t, tv)
	slow := make(chan struct{}, 1)
	origin := media(t, slow)
	first := make(chan error, 1)
	go func() { first <- c.PlaySong(t.Context(), origin+"/slow") }()
	<-slow
	if err := c.PlaySong(t.Context(), origin+"/song.mp4"); err != nil {
		t.Fatal(err)
	}
	if err := <-first; err != errSuperseded {
		t.Errorf("前一首的错误 = %v", err)
	}
	if actions, _ := tv.take(); !slices.Equal(actions, loading) {
		t.Errorf("命令 = %v", actions)
	}

	ctx, cancel := context.WithCancel(t.Context())
	go func() { first <- c.PlaySong(ctx, origin+"/slow") }()
	<-slow
	cancel()
	if err := <-first; err == nil {
		t.Error("取消后应返回错误")
	}
	if actions, _ := tv.take(); len(actions) != 0 {
		t.Errorf("取消后仍发送了 %v", actions)
	}
}

func TestLiveCannotSeekAndEndsWithStop(t *testing.T) {
	tv := &fakeTV{}
	c, options := newTestCaster(t, tv)
	options.SetHLS(true)
	if err := c.PlaySong(t.Context(), media(t, nil)+"/live.m3u8"); err != nil {
		t.Fatal(err)
	}
	_, uri := tv.take()
	if !c.Live() || c.Capabilities().Seek || c.Seek(t.Context(), 10) == nil {
		t.Error("直播不应允许定位")
	}
	if err := c.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if resp, err := http.Get(uri); err != nil || resp.StatusCode != http.StatusGone {
		t.Errorf("停止后直播地址仍可用：%v, %v", resp, err)
	}
	if s, _ := c.Snapshot(); s.Playing {
		t.Error("停止后不应显示正在播放")
	}
}

// 声音偏移要重新加载才生效，加载失败时恢复原值，暂停状态保持不变。
func TestAudioDelayReloadsAtCurrentPosition(t *testing.T) {
	tv := &fakeTV{}
	c, _ := newTestCaster(t, tv)
	if err := c.SetAudioDelay(t.Context(), 100); err != cast.ErrUnsupported {
		t.Fatalf("没有播放时 err = %v", err)
	}
	if err := c.PlaySong(t.Context(), media(t, nil)+"/song.mp4"); err != nil {
		t.Fatal(err)
	}
	tv.take()
	// 示例文件没有真正的索引，准备会失败。
	if err := c.SetAudioDelay(t.Context(), 100); err == nil {
		t.Fatal("应报告准备失败")
	}
	if err := c.PlaySong(t.Context(), media(t, nil)+"/song.mp4"); err != nil {
		t.Fatal(err)
	}
	if delay, ok := c.AudioDelay(); !ok || delay != 0 {
		t.Errorf("失败后声音偏移 = %d, %t", delay, ok)
	}
}
