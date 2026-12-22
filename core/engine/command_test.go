package engine

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"karamas/core/model"
	"karamas/core/playlist"
)

// pageCaster 的命令在 ctx 取消后失败，与真实投屏器一样。
type pageCaster struct{ *fakeCaster }

func (pageCaster) Resume(ctx context.Context) error                      { return ctx.Err() }
func (pageCaster) Pause(ctx context.Context) error                       { return ctx.Err() }
func (pageCaster) Stop(ctx context.Context) error                        { return ctx.Err() }
func (pageCaster) Seek(ctx context.Context, _ int) error                 { return ctx.Err() }
func (pageCaster) SetVolume(ctx context.Context, _ int) error            { return ctx.Err() }
func (pageCaster) SetAudioDelay(ctx context.Context, _ int) error        { return ctx.Err() }
func (pageCaster) AudioDelay() (int, bool)                               { return 0, true }
func (pageCaster) SetDanmaku(ctx context.Context, _ bool) error          { return ctx.Err() }
func (pageCaster) SetQuality(ctx context.Context, _ model.Quality) error { return ctx.Err() }
func (pageCaster) SetChoice(ctx context.Context, _ model.Choice) error   { return ctx.Err() }
func (pageCaster) Quality() (model.Quality, bool)                        { return model.P720, true }
func (pageCaster) Format() (model.Format, bool)                          { return model.MP4, true }

// 页面跳转或关闭会取消它发起的调用。改变播放状态的命令仍要做完，查询可以随之放弃。
func TestCommandsOutliveCallingPage(t *testing.T) {
	room := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/nextSong") {
			io.WriteString(w, `{"success":true}`)
			return
		}
		io.WriteString(w, `{"changed":true,"hash":"H","list":{"singing":{"id":"A","url":"A","title":"A"}}}`)
	}))
	defer room.Close()
	e := newTestEngine(t, pageCaster{newFake(true)}, room.URL)
	e.withGate(func(g *playlist.Gate) {
		g.SwitchTo(song("A"))
		g.PlaySucceeded(g.Revision(), false, time.Now())
	})
	page, closePage := context.WithCancel(t.Context())
	closePage()

	for _, command := range []struct {
		name string
		run  func() error
	}{
		{"刷新歌单", func() error { return e.RefreshPlaylist(page) }},
		{"切歌", func() error { return e.SwitchSong(page, true) }},
		{"定位", func() error { return e.Seek(page, 10) }},
		{"暂停", func() error { _, err := e.SetPlaying(page, false); return err }},
		{"切换播放", func() error { _, err := e.TogglePause(page); return err }},
		{"设置音量", func() error { _, err := e.SetVolume(page, 30); return err }},
		{"调节音量", func() error { return e.ChangeVolume(page, 5) }},
		{"声音偏移", func() error { _, err := e.SetAudioDelay(page, 100); return err }},
		{"弹幕", func() error { _, err := e.SetDanmaku(page, true); return err }},
		{"协议清晰度", func() error { return e.SetQuality(page, model.P720) }},
		{"清晰度", func() error {
			_, err := e.SetChoice(page, model.Choice{Quality: model.P720, Format: model.MP4})
			return err
		}},
		{"分 P", func() error {
			// 房间里不是 B 站视频，走到识别这一步就说明请求没有被取消。
			_, err := e.SelectPart(page, "A", 1)
			if failed, ok := errors.AsType[*playlist.Error](err); ok && failed.Code == "UNSUPPORTED" {
				return nil
			}
			return err
		}},
		{"停止投屏", func() error { return e.StopCasting(page) }},
	} {
		if err := command.run(); err != nil {
			t.Errorf("页面关闭后%s没有做完：%v", command.name, err)
		}
	}

	if _, err := e.MediaQualities(page, room.URL+"/song.m3u8"); !errors.Is(err, context.Canceled) {
		t.Errorf("页面关闭后清晰度查询返回 %v，应随之取消", err)
	}

	// 会话结束后，命令不能再发给设备。
	e.close()
	if err := e.Seek(t.Context(), 10); !errors.Is(err, errStopped) {
		t.Errorf("会话结束后定位返回 %v", err)
	}
}
