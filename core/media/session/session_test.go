package session

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"karamas/core/media/virtualfile"
	"karamas/core/model"
	"karamas/core/upstream"
)

func request(song string, format model.Format) Request {
	return Request{Song: song, Preferred: model.Choice{Quality: model.P720, Format: format}, Allowed: []model.Format{model.MP4, model.DASH, model.HLS}}
}

func (s *Sessions) fakePrepare(prepare func(context.Context, *Session) (Media, error)) {
	s.prepare = prepare
}

// 旧地址不能让已切走的歌曲恢复播放。
func TestOldPathsCannotReactivateSong(t *testing.T) {
	sessions := New()
	first := sessions.Activate(request("https://example.invalid/one.mp4", model.MP4))
	second := sessions.Activate(request("https://example.invalid/two.mp4", model.DASH))
	if !first.Stopped() {
		t.Error("换歌后旧会话应失效")
	}
	if _, err := first.Prepare(t.Context()); err != ErrStopped {
		t.Errorf("旧会话准备的错误 = %v", err)
	}
	if s, _ := sessions.Find(first.Path()); s != nil {
		t.Error("旧地址仍能找到会话")
	}
	if s, _ := sessions.Find(second.Path()); s != second {
		t.Error("当前地址找不到会话")
	}
	// 新服务的代次接着递增，旧服务发出的地址不会撞上。
	if s, _ := New().Find(second.Path()); s != nil {
		t.Error("另一个服务接受了这个地址")
	}
	sessions.Clear()
	if !second.Stopped() || sessions.Current() != nil {
		t.Error("清除后会话应失效")
	}
}

func TestPathsRequireTokenAndMatchFormat(t *testing.T) {
	sessions := New()
	for _, c := range []struct {
		format model.Format
		local  bool
		suffix string
		name   string
	}{
		{model.MP4, false, ".mp4", "mp4"},
		{model.DASH, false, ".mp4", "mp4"},
		{model.TS, false, ".ts", "ts"},
		{model.HLS, false, "/master.m3u8", "master.m3u8"},
		{model.DASH, true, "/source", "source"},
		{model.HLS, true, "/master.m3u8", "master.m3u8"},
	} {
		r := request("song", c.format)
		r.Local = c.local
		s := sessions.Activate(r)
		path := sessions.ProxyPath(s.Path())
		resource, ok := sessions.Resource(path)
		found, name := sessions.Find(resource)
		if !ok || found != s || name != c.name || path[len(path)-len(c.suffix):] != c.suffix {
			t.Errorf("%+v: path = %s, ok = %t, name = %q", c, path, ok, name)
		}
	}
	for _, path := range []string{"", "__ktv_media/1.mp4", "wrong/__ktv_media/1.mp4", sessions.token} {
		if _, ok := sessions.Resource(path); ok {
			t.Errorf("%q 应被拒绝", path)
		}
	}
	for _, resource := range []string{"", "__ktv_media/", "__ktv_media/x.mp4", "https://example.invalid/segment.ts"} {
		if s, _ := sessions.Find(resource); s != nil {
			t.Errorf("%q 不应对应会话", resource)
		}
	}
}

// 设备常先探测再断开：断开的请求不能中断准备，也不能触发第二次取源。
func TestPreparationIsSharedAndSurvivesDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sessions := New()
		var calls atomic.Int32
		media := &direct{mime: virtualfile.MIMEMP4, player: PlayerNative}
		sessions.fakePrepare(func(ctx context.Context, s *Session) (Media, error) {
			if calls.Add(1) == 1 {
				return nil, errors.New("上游暂时失败")
			}
			select {
			case <-time.After(3 * time.Second):
				return media, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		s := sessions.Activate(request("song", model.MP4))
		if _, err := s.Prepare(t.Context()); err == nil {
			t.Fatal("首次准备应失败")
		}
		probe, disconnect := context.WithTimeout(t.Context(), time.Second)
		defer disconnect()
		if _, err := s.Prepare(probe); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("断开的请求 err = %v", err)
		}
		for range 2 {
			if got, err := s.Prepare(t.Context()); got != media || err != nil {
				t.Fatalf("media = %v, err = %v", got, err)
			}
		}
		if calls.Load() != 2 {
			t.Fatalf("失败后应重试一次，之后共用结果，实际取源 %d 次", calls.Load())
		}
	})
}

func TestSwitchingSongInterruptsPreparation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sessions := New()
		stopped := make(chan struct{})
		sessions.fakePrepare(func(ctx context.Context, s *Session) (Media, error) {
			<-ctx.Done()
			close(stopped)
			return nil, ctx.Err()
		})
		s := sessions.Activate(request("song", model.MP4))
		result := make(chan error, 1)
		go func() { _, err := s.Prepare(t.Context()); result <- err }()
		synctest.Wait()
		sessions.Clear()
		if err := <-result; err != ErrStopped {
			t.Fatalf("err = %v", err)
		}
		<-stopped
	})
}

func TestAudioDelayRange(t *testing.T) {
	sessions := New()
	if sessions.SetAudioDelay(5001) == nil || sessions.SetAudioDelay(-5001) == nil {
		t.Error("超出范围的偏移应被拒绝")
	}
	if err := sessions.SetAudioDelay(-300); err != nil {
		t.Fatal(err)
	}
	if err := sessions.SetAudioDelay(9999); err == nil {
		t.Fatal("应被拒绝")
	}
	for _, c := range []struct {
		name      string
		media     Media
		hlsDirect bool
		want      bool
	}{
		{"MP4 文件", &direct{adjustable: true}, false, true},
		{"未识别封装", &direct{}, false, false},
		{"设备直连", &direct{adjustable: true}, true, false},
		{"分轨", &tracks{}, false, true},
		{"直播 HLS", &stream{live: true}, false, false},
		{"直播 DASH", &stream{live: true, adjustable: true}, true, true},
	} {
		sessions.fakePrepare(func(context.Context, *Session) (Media, error) { return c.media, nil })
		r := request("song", model.MP4)
		r.HLSDirect = c.hlsDirect
		s := sessions.Activate(r)
		if _, ok := s.AudioDelay(); ok {
			t.Errorf("%s：准备完成前不应报告偏移", c.name)
		}
		if _, err := s.Prepare(t.Context()); err != nil {
			t.Fatal(err)
		}
		if delay, ok := s.AudioDelay(); ok != c.want || ok && delay != -300 {
			t.Errorf("%s：delay = %d, ok = %t", c.name, delay, ok)
		}
	}
}

// 加载失败时不提示；播放命令送达后等满才提示；设备来过就不再提示。
func TestUnfetchedOnlyAfterConfirmedSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var watch FetchWatch
		expect := func(want bool, step string) {
			t.Helper()
			if got := watch.Unfetched(); got != want {
				t.Fatalf("%s：Unfetched = %t", step, got)
			}
		}
		expect(false, "没有投屏")
		watch.Begin()
		time.Sleep(time.Hour)
		expect(false, "播放命令未送达")
		watch.Confirm()
		time.Sleep(fetchWait - time.Millisecond)
		expect(false, "未等满")
		time.Sleep(time.Millisecond)
		expect(true, "等满后没有访问")
		watch.Record()
		expect(false, "已访问")

		watch.Begin()
		watch.Confirm()
		time.Sleep(fetchWait)
		expect(true, "新地址要重新取到")
		watch.End()
		expect(false, "改用直连")

		watch.Begin()
		watch.Record()
		watch.Confirm()
		time.Sleep(fetchWait)
		expect(false, "播放命令送达前的预取也算取到")
	})
}

// 一次读取可能同时跨过文件头和两路上游，各段要落在正确的位置。
func TestFileInterleavesHeaderAndSources(t *testing.T) {
	video, audio := []byte("VIDEOvideo"), []byte("AUDIOaudio")
	upstreams := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := video
		if r.URL.Path == "/audio" {
			data = audio
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	}))
	defer upstreams.Close()
	want := []byte("headVIDEOAUDIOvideoaudio")
	virtual := &virtualfile.File{
		MIME: virtualfile.MIMEMP4, Prefix: []byte("head"), Size: int64(len(want)),
		Sources: []virtualfile.Source{{URL: upstreams.URL + "/video", Size: 10}, {URL: upstreams.URL + "/audio", Size: 10}},
		Extents: []virtualfile.Extent{
			{Output: upstream.Range{Start: 4, End: 9}, Source: 0, SourceStart: 0},
			{Output: upstream.Range{Start: 9, End: 14}, Source: 1, SourceStart: 0},
			{Output: upstream.Range{Start: 14, End: 19}, Source: 0, SourceStart: 5},
			{Output: upstream.Range{Start: 19, End: 24}, Source: 1, SourceStart: 5},
		},
	}
	sessions := New()
	sessions.fakePrepare(func(_ context.Context, s *Session) (Media, error) { return s.newFile(virtual, "") })
	s := sessions.Activate(request("song", model.DASH))
	media, err := s.Prepare(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	resource, err := media.Resource(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	content := resource.(*Content)
	for start := range want {
		got := make([]byte, len(want)-start)
		if err := content.ReadAt(t.Context(), got, int64(start)); err != nil || !bytes.Equal(got, want[start:]) {
			t.Fatalf("从 %d 读取：got = %q, err = %v", start, got, err)
		}
	}

	// 定位只中断之前的响应，换歌中断全部。
	before, done := content.Open(t.Context())
	defer done()
	interrupt := s.MarkStreams()
	after, done := content.Open(t.Context())
	defer done()
	interrupt()
	if before.Err() == nil || after.Err() != nil {
		t.Fatalf("定位后：before = %v, after = %v", before.Err(), after.Err())
	}
	sessions.Clear()
	select {
	case <-after.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("换歌后响应没有中断")
	}
	if err := content.ReadAt(t.Context(), make([]byte, 5), 0); err == nil {
		t.Fatal("换歌后不应再读到数据")
	}
}
