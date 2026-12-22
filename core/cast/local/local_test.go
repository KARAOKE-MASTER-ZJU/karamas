package local

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"karamas/core/media/server"
	"karamas/core/media/session"
	"karamas/core/model"
)

const waiting = 10 * time.Second

func newPlayer(t *testing.T) (*Caster, chan Command) {
	t.Helper()
	srv, err := server.StartLocal()
	if err != nil {
		t.Fatal(err)
	}
	commands := make(chan Command, 8)
	c := NewCaster(srv, model.Choice{Quality: model.P720, Format: model.MP4}, func(command Command) error {
		commands <- command
		return nil
	})
	t.Cleanup(func() { c.Close(); srv.Close() })
	return c, commands
}

func receive(t *testing.T, commands chan Command, kind string) Command {
	t.Helper()
	select {
	case command := <-commands:
		if command.Action.Kind != kind {
			t.Fatalf("命令 = %+v，应为 %s", command.Action, kind)
		}
		return command
	case <-time.After(waiting):
		t.Fatalf("没有收到 %s", kind)
		return Command{}
	}
}

func status(command Command, acknowledged bool) Report {
	return Report{SessionID: command.SessionID, CommandID: command.CommandID, Current: 20, Total: 90, Volume: 50, Acknowledged: acknowledged}
}

func report(t *testing.T, c *Caster, r Report) {
	t.Helper()
	if ok, err := c.Report(r); !ok || err != nil {
		t.Fatalf("状态没有被接收：%t, %v", ok, err)
	}
}

func start(f func(context.Context) error, t *testing.T) chan error {
	result := make(chan error, 1)
	go func() { result <- f(t.Context()) }()
	return result
}

// 自动播放被拒绝等播放器错误必须使控制请求失败，不能被当成播放成功。
func TestRejectedPlaybackFails(t *testing.T) {
	c, commands := newPlayer(t)
	result := start(c.Resume, t)
	rejected := status(receive(t, commands, "play"), true)
	rejected.Error = new("播放被拒绝")
	report(t, c, rejected)
	if err := <-result; err == nil || err.Error() != "播放被拒绝" {
		t.Fatalf("err = %v", err)
	}
	if s, _ := c.Snapshot(); s.Playing || s.Ended != nil {
		t.Fatalf("快照 = %+v", s)
	}
}

// 迟到或属于其他会话的状态不能影响当前播放，超过有效期后也不再当作正在播放。
func TestOnlyCurrentReportsCount(t *testing.T) {
	c, commands := newPlayer(t)
	result := start(c.Resume, t)
	first := receive(t, commands, "play")
	report(t, c, status(first, true))
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	result = start(c.Pause, t)
	second := receive(t, commands, "pause")
	foreign := status(second, true)
	foreign.SessionID = "other"
	for _, r := range []Report{status(first, true), foreign} {
		if ok, err := c.Report(r); ok || err != nil {
			t.Errorf("过期状态被接收：%+v", r)
		}
	}
	invalid := status(second, true)
	invalid.Volume = 101
	if _, err := c.Report(invalid); err == nil {
		t.Error("无效音量应报错")
	}
	paused := status(second, true)
	paused.Paused, paused.Seeking = true, true
	report(t, c, paused)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if s, _ := c.Snapshot(); s.Playing || s.Progress.Current != 20 || c.CanAutoAdvance() {
		t.Errorf("快照 = %+v，拖动时不应自动切歌", s)
	}
}

func TestUnresponsivePlayerTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		commands := make(chan Command, 8)
		c := NewCaster(nil, model.Choice{}, func(command Command) error { commands <- command; return nil })
		started := time.Now()
		if err := c.Resume(t.Context()); err != errTimeout || time.Since(started) != commandTimeout {
			t.Fatalf("err = %v，耗时 %s", err, time.Since(started))
		}
		late := receive(t, commands, "play")
		receive(t, commands, "error")
		if ok, _ := c.Report(status(late, true)); ok {
			t.Error("超时后迟到的确认不应生效")
		}

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := c.Pause(ctx); err != context.DeadlineExceeded {
			t.Errorf("取消后应立即返回：%v", err)
		}
	})
}

func mediaServer(t *testing.T) string {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const flv = "FLV\x01\x05\x00\x00\x00\x09"
		switch r.URL.RawQuery {
		case "stream":
			io.WriteString(w, flv)
			http.NewResponseController(w).Flush()
			<-r.Context().Done()
		case "vod":
			w.Header().Set("Content-Type", "video/x-flv")
			w.Header().Set("Content-Length", strconv.Itoa(len(flv)))
			io.WriteString(w, flv)
		default:
			w.Header().Set("Content-Type", "video/mp4")
			io.WriteString(w, "\x00\x00\x00\x18ftypisom")
		}
	}))
	t.Cleanup(origin.Close)
	return origin.URL
}

// 静音只改变有效音量；重新加载媒体时仍要保留滑块音量，供取消静音后恢复。
func TestMuteKeepsVolumeAcrossReload(t *testing.T) {
	origin := mediaServer(t)
	c, commands := newPlayer(t)
	muted := func(command Command, acknowledged, mute bool) Report {
		r := status(command, acknowledged)
		r.Volume, r.Muted = 73, mute
		return r
	}
	volume := func() int { v, _, _ := c.Volume(t.Context()); return v }

	result := start(c.Resume, t)
	report(t, c, muted(receive(t, commands, "play"), true, true))
	if err := <-result; err != nil || volume() != 0 {
		t.Fatalf("err = %v，音量 = %d", err, volume())
	}
	result = start(func(ctx context.Context) error { return c.PlaySong(ctx, origin+"/video.mp4") }, t)
	report(t, c, muted(receive(t, commands, "loading"), true, true))
	loaded := receive(t, commands, "load")
	if *loaded.Action.Volume != 73 || !*loaded.Action.Muted {
		t.Fatalf("加载命令 = %+v", loaded.Action)
	}
	report(t, c, muted(loaded, true, true))
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	report(t, c, muted(loaded, false, false))
	if volume() != 73 {
		t.Fatalf("取消静音后音量 = %d", volume())
	}
}

// 封装格式不决定是不是直播，由播放器确认后再更新直播状态和定位能力。
func TestLoadKeepsLiveAndSeekContract(t *testing.T) {
	origin := mediaServer(t)
	for _, test := range []struct {
		path   string
		player session.PlayerType
		live   bool
		size   int64
	}{
		{"/stream?stream", session.PlayerFLV, true, 0},
		{"/video.mp4?vod", session.PlayerFLV, false, 9},
		{"/video.flv", session.PlayerNative, false, 0},
	} {
		c, commands := newPlayer(t)
		result := start(func(ctx context.Context) error { return c.load(ctx, origin+test.path, 42, true) }, t)
		report(t, c, status(receive(t, commands, "loading"), true))
		loaded := receive(t, commands, "load")
		a := loaded.Action
		if *a.Live || *a.Position != 42 || a.MediaType != test.player || (a.FileSize != nil) != (test.size > 0) || a.FileSize != nil && *a.FileSize != test.size {
			t.Errorf("%s：加载命令 = %+v", test.path, a)
		}
		playing := status(loaded, true)
		playing.Live = test.live
		report(t, c, playing)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		if c.Live() != test.live || c.Capabilities().Seek == test.live {
			t.Errorf("%s：直播 = %t，可定位 = %t", test.path, c.Live(), c.Capabilities().Seek)
		}
	}
}
