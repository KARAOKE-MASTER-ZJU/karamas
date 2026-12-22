package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"karamas/core/cast"
	"karamas/core/cast/local"
	"karamas/core/media/server"
	"karamas/core/media/session"
	"karamas/core/model"
	"karamas/core/playlist"
	"karamas/core/settings"
)

// fakeCaster 起播时等待 reply，其余命令立即成功。
type fakeCaster struct {
	cast.Unsupported
	hardware bool
	started  chan string
	reply    chan struct{}

	mu        sync.Mutex
	playErr   error
	volumeErr error
	songs     []string
	snapshot  *cast.Snapshot
	progress  func() (cast.Progress, error)
	refresh   func(context.Context)
	frozen    bool
	volumes   []int
	// readVolume 设备读回的音量，负数表示没有给出。
	readVolume int
	readErr    error
}

func newFake(hardware bool) *fakeCaster {
	return &fakeCaster{
		hardware:   hardware,
		started:    make(chan string, 10),
		reply:      make(chan struct{}, 10),
		readVolume: -1,
		progress:   func() (cast.Progress, error) { return cast.Progress{Total: 180}, nil },
	}
}

func (f *fakeCaster) with(apply func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	apply()
}

func (f *fakeCaster) Kind() cast.Kind {
	if f.hardware {
		return cast.DLNA
	}
	return cast.Bilibili
}

func (f *fakeCaster) Capabilities() cast.Capabilities {
	return cast.Capabilities{HardwareProgress: f.hardware, Seek: true, AbsoluteVolume: f.hardware}
}

func (f *fakeCaster) PlaySong(ctx context.Context, song string) error {
	f.with(func() { f.songs = append(f.songs, song) })
	f.started <- song
	select {
	case <-f.reply:
	case <-ctx.Done():
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.playErr
}

func (f *fakeCaster) setPlaying(playing bool) error {
	f.with(func() {
		if f.snapshot != nil {
			f.snapshot.Playing = playing
		}
	})
	return nil
}

func (f *fakeCaster) Resume(context.Context) error    { return f.setPlaying(true) }
func (f *fakeCaster) Pause(context.Context) error     { return f.setPlaying(false) }
func (f *fakeCaster) Stop(context.Context) error      { return nil }
func (f *fakeCaster) Seek(context.Context, int) error { return nil }
func (f *fakeCaster) FreezeProgress()                 { f.with(func() { f.frozen = true }) }

func (f *fakeCaster) Progress(context.Context) (cast.Progress, error) {
	f.mu.Lock()
	query := f.progress
	f.mu.Unlock()
	return query()
}

func (f *fakeCaster) Refresh(ctx context.Context) {
	if f.refresh != nil {
		f.refresh(ctx)
	}
}

func (f *fakeCaster) Snapshot() (cast.Snapshot, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.snapshot == nil {
		return cast.Snapshot{}, false
	}
	return *f.snapshot, true
}

func (f *fakeCaster) SetVolume(_ context.Context, volume int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.volumeErr != nil {
		return f.volumeErr
	}
	f.volumes = append(f.volumes, volume)
	return nil
}

func (f *fakeCaster) Volume(context.Context) (int, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.readVolume, f.readVolume >= 0, f.readErr
}

func (f *fakeCaster) played() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.songs)
}

func newTestEngine(t *testing.T, caster cast.Caster, server string) *Engine {
	e := newEngine(caster, &session.Durations{}, settings.NewDLNA(), func(onSong func(string)) *playlist.Manager {
		return playlist.NewManager(server, "test", onSong)
	})
	t.Cleanup(e.close)
	return e
}

func song(name string) *playlist.Song { return &playlist.Song{ID: name, URL: name} }

func (e *Engine) withGate(apply func(*playlist.Gate)) {
	e.gate.Lock()
	defer e.gate.Unlock()
	apply(e.gate)
}

// playingEngine 设备已确认在播 A。
func playingEngine(t *testing.T, caster cast.Caster) *Engine {
	e := newTestEngine(t, caster, "http://127.0.0.1:1")
	e.withGate(func(g *playlist.Gate) {
		g.SwitchTo(song("A"))
		if !g.PlaySucceeded(g.Revision(), false, time.Now()) {
			t.Fatal("起播未确认")
		}
	})
	return e
}

// switchedEngine 设备播完 A，正要换到 B。
func switchedEngine(t *testing.T, caster cast.Caster) *Engine {
	e := playingEngine(t, caster)
	e.withGate(func(g *playlist.Gate) {
		g.Filter(g.Revision(), 240, 300)
		if !g.ObserveProgress(300, 300) {
			t.Fatal("A 播完时未触发切歌")
		}
		g.SwitchTo(song("B"))
	})
	e.playing.Store(false)
	return e
}

type played struct {
	outcome Outcome
	err     error
}

func async(run func() (Outcome, error)) <-chan played {
	result := make(chan played, 1)
	go func() {
		outcome, err := run()
		result <- played{outcome, err}
	}()
	return result
}

func receive[T any](t *testing.T, values <-chan T) T {
	t.Helper()
	select {
	case value := <-values:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("等待超时")
		panic("unreachable")
	}
}

func expect(t *testing.T, got played, want Outcome) {
	t.Helper()
	if got.err != nil || got.outcome != want {
		t.Fatalf("播放结果为 %q、%v，应为 %q", got.outcome, got.err, want)
	}
}

func expectSongs(t *testing.T, f *fakeCaster, want ...string) {
	t.Helper()
	if got := f.played(); !slices.Equal(got, want) {
		t.Fatalf("投屏了 %v，应为 %v", got, want)
	}
}

func TestRetryAfterFailedPlayback(t *testing.T) {
	for _, first := range []string{"起播", "重投"} {
		t.Run(first, func(t *testing.T) {
			f := newFake(true)
			f.playErr = errors.New("play failed")
			e := switchedEngine(t, f)
			f.reply <- struct{}{}
			run := e.Recast
			if first == "起播" {
				run = func() (Outcome, error) { return e.play("B") }
			}
			if _, err := run(); err == nil || err.Error() != "play failed" {
				t.Fatalf("应保留设备错误，得到 %v", err)
			}
			if e.Playing() {
				t.Fatal("失败后仍显示正在播放")
			}
			f.with(func() { f.playErr = nil })
			f.reply <- struct{}{}
			outcome, err := e.Recast()
			expect(t, played{outcome, err}, Played)
			expectSongs(t, f, "B", "B")
			e.withGate(func(g *playlist.Gate) {
				if current, total := g.Filter(g.Revision(), 0, 180); current != 0 || total != 180 {
					t.Fatalf("起播后进度为 %d/%d", current, total)
				}
				if !g.ObserveProgress(180, 180) {
					t.Fatal("重投成功后未重新启用自动切歌")
				}
			})
		})
	}
}

func TestRecastPreemptsPlaybackAndMasksOldProgress(t *testing.T) {
	f := newFake(false)
	e := switchedEngine(t, f)
	old := async(func() (Outcome, error) { return e.play("B") })
	receive(t, f.started)
	latest := async(e.Recast)
	receive(t, f.started)
	expect(t, receive(t, old), Superseded)
	e.withGate(func(g *playlist.Gate) {
		if current, total := g.Filter(g.Revision(), 298, 300); current != -1 || total != -1 {
			t.Fatalf("起播期间漏过旧进度 %d/%d", current, total)
		}
		if g.ObserveProgress(298, 300) {
			t.Fatal("旧进度触发了切歌")
		}
	})
	f.reply <- struct{}{}
	expect(t, receive(t, latest), Played)
	expectSongs(t, f, "B", "B")
}

func TestOnlyLastRecastConfirms(t *testing.T) {
	f := newFake(false)
	e := switchedEngine(t, f)
	first := async(e.Recast)
	receive(t, f.started)
	second := async(e.Recast)
	receive(t, f.started)
	expect(t, receive(t, first), Superseded)
	latest := async(e.Recast)
	receive(t, f.started)
	expect(t, receive(t, second), Superseded)

	// 房间回显同一首歌时不打断正在进行的重投。
	expect(t, receive(t, async(func() (Outcome, error) { return e.play("B") })), Superseded)
	if e.Playing() {
		t.Fatal("设备确认前显示了正在播放")
	}
	f.reply <- struct{}{}
	expect(t, receive(t, latest), Played)
	if !e.Playing() {
		t.Fatal("设备确认后未显示正在播放")
	}
	expectSongs(t, f, "B", "B", "B")
}

func TestDifferentSongSupersedesRecast(t *testing.T) {
	f := newFake(true)
	e := switchedEngine(t, f)
	previous := async(e.Recast)
	receive(t, f.started)
	e.withGate(func(g *playlist.Gate) { g.SwitchTo(song("C")) })
	next := async(func() (Outcome, error) { return e.play("C") })
	receive(t, f.started)
	expect(t, receive(t, previous), Superseded)
	f.reply <- struct{}{}
	expect(t, receive(t, next), Played)
	expectSongs(t, f, "B", "C")
}

func TestQueuedRecastsStartOnce(t *testing.T) {
	f := newFake(false)
	e := switchedEngine(t, f)
	if err := e.playback.Lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	first := async(e.Recast)
	for {
		e.activeMu.Lock()
		queued := e.active != nil
		e.activeMu.Unlock()
		if queued {
			break
		}
		time.Sleep(time.Millisecond)
	}
	latest := async(e.Recast)
	expect(t, receive(t, first), Superseded)
	expectSongs(t, f)
	e.playback.Unlock()
	receive(t, f.started)
	f.reply <- struct{}{}
	expect(t, receive(t, latest), Played)
	expectSongs(t, f, "B")
}

func TestStoppingSessionCancelsRecast(t *testing.T) {
	f := newFake(false)
	e := switchedEngine(t, f)
	pending := async(e.Recast)
	receive(t, f.started)
	e.close()
	expect(t, receive(t, pending), Superseded)
	if _, err := e.SetPlaying(t.Context(), false); !errors.Is(err, errStopped) {
		t.Fatalf("会话结束后的命令返回 %v", err)
	}
}

func TestRecastWithoutSong(t *testing.T) {
	f := newFake(false)
	e := newTestEngine(t, f, "http://127.0.0.1:1")
	outcome, err := e.Recast()
	expect(t, played{outcome, err}, NoCurrentSong)
	expectSongs(t, f)
}

func TestRecastTimeoutAllowsAnotherAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(false)
		e := switchedEngine(t, f)
		if _, err := e.Recast(); !errors.Is(err, errRecastTimeout) {
			t.Fatalf("超时返回 %v", err)
		}
		f.reply <- struct{}{}
		outcome, err := e.Recast()
		expect(t, played{outcome, err}, Played)
	})
}

func TestLateConfirmationCannotReleaseNewerSwitch(t *testing.T) {
	f := newFake(true)
	e := switchedEngine(t, f)
	pending := async(func() (Outcome, error) { return e.play("B") })
	receive(t, f.started)
	e.withGate(func(g *playlist.Gate) { g.SwitchTo(song("C")) })
	f.reply <- struct{}{}
	expect(t, receive(t, pending), Superseded)
	e.withGate(func(g *playlist.Gate) {
		if g.ObserveProgress(300, 300) {
			t.Fatal("旧确认重新启用了自动切歌")
		}
		if current, _ := g.Filter(g.Revision(), 0, 180); current != -1 {
			t.Fatal("旧确认解除了新歌的等待状态")
		}
	})
}

// 乐观切歌时设备已先放上下一首，房间确认换到这首后不能再投屏一次。
func TestRoomConfirmingPlayingSongDoesNotRecast(t *testing.T) {
	f := newFake(false)
	e := playingEngine(t, f)
	outcome, err := e.play("A")
	expect(t, played{outcome, err}, Played)
	expectSongs(t, f)
}

func TestDevicePauseDrivesDisplayAndToggle(t *testing.T) {
	f := newFake(false)
	f.snapshot = &cast.Snapshot{Progress: cast.Progress{Current: 37, Total: 212}}
	e := playingEngine(t, f)
	if current, total := e.sampleProgress(t.Context()); current != 37 || total != 212 {
		t.Fatalf("进度为 %d/%d", current, total)
	}
	if e.Playing() {
		t.Fatal("设备暂停未更新播放状态")
	}
	if playing, err := e.TogglePause(t.Context()); err != nil || !playing || !e.Playing() {
		t.Fatalf("设备暂停后点击按钮应恢复播放，得到 %v、%v", playing, err)
	}
	// 没有快照的设备退回最近一次命令的结果。
	f.with(func() { f.snapshot = nil })
	if !e.Playing() {
		t.Fatal("没有快照时丢失了播放状态")
	}
	if current, total := e.sampleProgress(t.Context()); current != 0 || total != 180 {
		t.Fatalf("没有快照时进度为 %d/%d", current, total)
	}
}

// 设备查询迟迟不返回时，独立采样仍须更新显示并触发末尾切歌；暂停时保留切歌机会。
func TestPendingDeviceQueryDoesNotBlockProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(true)
		f.refresh = func(ctx context.Context) { <-ctx.Done() }
		f.snapshot = &cast.Snapshot{Progress: cast.Progress{Current: 178, Total: 180}}
		e := playingEngine(t, f)
		go e.every(time.Second, e.refreshPlayback)
		go e.every(time.Second, func(ctx context.Context) { e.sampleProgress(ctx) })
		synctest.Wait()
		if state := e.State(); state.Current != 178 || state.Total != 180 {
			t.Fatalf("进度为 %d/%d", state.Current, state.Total)
		}
		f.with(func() {
			if f.frozen {
				t.Error("暂停时已提前触发切歌")
			}
			f.snapshot.Playing = true
			f.snapshot.Progress.Current = 180
		})
		time.Sleep(time.Second)
		synctest.Wait()
		f.with(func() {
			if !f.frozen {
				t.Error("查询未返回时没有按进度切歌")
			}
		})
	})
}

func TestQueryFailureKeepsProgressUntilSongChanges(t *testing.T) {
	f := newFake(false)
	f.progress = func() (cast.Progress, error) { return cast.Progress{Current: 30, Total: 180}, nil }
	e := playingEngine(t, f)
	e.sampleProgress(t.Context())
	f.with(func() {
		f.progress = func() (cast.Progress, error) { return cast.Progress{}, errors.New("查询失败") }
	})
	e.sampleProgress(t.Context())
	if state := e.State(); state.Current != 30 {
		t.Fatalf("查询失败后进度为 %d", state.Current)
	}
	e.withGate(func(g *playlist.Gate) { g.SwitchTo(song("B")) })
	if state := e.State(); state.Current != -1 {
		t.Fatalf("换歌后仍显示 %d", state.Current)
	}
}

func TestLateQueryIsDiscarded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		during func(t *testing.T, e *Engine)
		song   string
		want   int
	}{
		{"定位之后", func(t *testing.T, e *Engine) {
			if err := e.Seek(t.Context(), 20); err != nil {
				t.Fatal(err)
			}
		}, "A", 20},
		{"换歌之后", func(t *testing.T, e *Engine) {
			e.withGate(func(g *playlist.Gate) {
				g.SwitchTo(song("B"))
				g.PlaySucceeded(g.Revision(), false, time.Now())
				g.Filter(g.Revision(), 0, 180)
			})
		}, "B", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(false)
			f.progress = func() (cast.Progress, error) { return cast.Progress{Current: 30, Total: 180}, nil }
			e := playingEngine(t, f)
			e.sampleProgress(t.Context())
			f.progress = func() (cast.Progress, error) {
				tc.during(t, e)
				return cast.Progress{Current: 178, Total: 180}, nil
			}
			e.sampleProgress(t.Context())
			state := e.State()
			if state.Song.URL != tc.song || state.Current != tc.want {
				t.Fatalf("显示 %s 的 %d 秒，应为 %s 的 %d 秒", state.Song.URL, state.Current, tc.song, tc.want)
			}
		})
	}
}

func TestVolumeCommandsAndDeviceReports(t *testing.T) {
	f := newFake(true)
	e := playingEngine(t, f)
	ctx := t.Context()
	expectVolume := func(want int) {
		t.Helper()
		if got := e.State().Volume; got != want {
			t.Fatalf("音量为 %d，应为 %d", got, want)
		}
	}
	expectVolume(0)
	set := func(volume int) {
		t.Helper()
		if _, err := e.SetVolume(ctx, volume); err != nil {
			t.Fatal(err)
		}
	}
	set(50)
	e.refreshVolume(ctx)
	expectVolume(50)
	var group sync.WaitGroup
	for range 2 {
		group.Go(func() {
			if err := e.ChangeVolume(ctx, 5); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	expectVolume(60)
	if err := e.ChangeVolume(ctx, -10); err != nil {
		t.Fatal(err)
	}
	expectVolume(50)

	f.with(func() { f.volumeErr = errors.New("volume failed") })
	if _, err := e.SetVolume(ctx, 80); err == nil {
		t.Fatal("设备拒绝时应返回错误")
	}
	expectVolume(50)

	f.with(func() { f.readVolume = 70 })
	e.refreshVolume(ctx)
	expectVolume(70)
	f.with(func() { f.readErr = errors.New("read failed") })
	e.refreshVolume(ctx)
	expectVolume(70)
	f.with(func() { f.readVolume, f.readErr = 0, nil })
	e.refreshVolume(ctx)
	expectVolume(0)

	// 设备读回一直是同一个旧值时，不覆盖本地设置的音量。
	f.with(func() { f.volumeErr = nil })
	set(40)
	e.refreshVolume(ctx)
	expectVolume(40)
}

func TestRefreshReturnsWhileSongIsStarting(t *testing.T) {
	room := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/songListInfo") {
			t.Errorf("请求了 %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"changed":true,"hash":"H1","list":{"singing":{"id":"B","url":"B"}}}`))
	}))
	defer room.Close()
	f := newFake(true)
	e := newTestEngine(t, f, room.URL)
	e.withGate(func(g *playlist.Gate) { g.SwitchTo(song("A")) })
	// 设备一直不确认播放，刷新仍要返回，并把起播交给会话任务。
	if err := e.RefreshPlaylist(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, f.started); got != "B" {
		t.Fatalf("投屏了 %s", got)
	}
}

// localEngine 使用真实的本机播放投屏器，返回发给播放器的命令。
func localEngine(t *testing.T) (*Engine, *local.Caster, <-chan local.Command) {
	srv, err := server.StartLocal()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	commands := make(chan local.Command, 10)
	caster := local.NewCaster(srv, model.Choice{Quality: model.P720, Format: model.MP4}, func(c local.Command) error {
		commands <- c
		return nil
	})
	return playingEngine(t, caster), caster, commands
}

func localReport(c local.Command) local.Report {
	return local.Report{SessionID: c.SessionID, CommandID: c.CommandID, Current: 180, Total: 180, Paused: true, Volume: 75}
}

// 页面控件等待定位确认时持有控制锁，回包必须仍能完成，避免播放器死锁。
func TestLocalAcknowledgementDoesNotWaitForControl(t *testing.T) {
	e, _, commands := localEngine(t)
	done := make(chan error, 1)
	go func() { done <- e.Seek(t.Context(), 10) }()
	report := localReport(receive(t, commands))
	report.Acknowledged, report.Current = true, 10
	if ok, err := e.ReportLocal(t.Context(), report); !ok || err != nil {
		t.Fatalf("确认被拒绝：%v、%v", ok, err)
	}
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
}

// 拖动未结束，或暂停且未播完时，不能消费当前歌曲的自动切歌机会。
func TestNativeScrubbingAndPauseDoNotAdvance(t *testing.T) {
	e, caster, commands := localEngine(t)
	resumed := make(chan error, 1)
	go func() { resumed <- caster.Resume(t.Context()) }()
	command := receive(t, commands)
	report := func(apply func(*local.Report)) {
		t.Helper()
		r := localReport(command)
		apply(&r)
		if _, err := e.ReportLocal(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	report(func(r *local.Report) { r.Acknowledged = true })
	if err := receive(t, resumed); err != nil {
		t.Fatal(err)
	}
	// 以真实起播恢复自动切歌机会，再检查各种交互是否把它用掉。
	advances := func() bool {
		var fired bool
		e.withGate(func(g *playlist.Gate) {
			fired = !g.ObserveFinished()
			g.PlaySucceeded(g.Revision(), false, time.Now())
		})
		return fired
	}
	for _, apply := range []func(*local.Report){
		func(r *local.Report) {},
		func(r *local.Report) { r.Paused, r.Seeking = false, true },
		func(r *local.Report) { r.Seeking, r.Ended = true, true },
	} {
		report(apply)
		e.sampleProgress(t.Context())
		if advances() {
			t.Fatal("原生操作期间已提前触发切歌")
		}
	}
	report(func(r *local.Report) { r.Paused = false })
	e.sampleProgress(t.Context())
	if !advances() {
		t.Fatal("恢复播放后未按进度切歌")
	}
	// 松开末尾的滑块后，即使处于暂停状态也允许结束切歌。
	report(func(r *local.Report) { r.Ended = true })
	e.sampleProgress(t.Context())
	if !advances() {
		t.Fatal("播放完成后未切歌")
	}
	// 旧曲还在播放时新歌已进入队列同步，原生播放事件不能解除新歌的等待状态。
	e.withGate(func(g *playlist.Gate) { g.SwitchTo(song("B")) })
	report(func(r *local.Report) { r.Paused, r.Ended = false, true })
	if current, _ := e.sampleProgress(t.Context()); current != -1 {
		t.Fatalf("新歌起播前显示了旧进度 %d", current)
	}
}
