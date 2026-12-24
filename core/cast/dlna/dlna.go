// Package dlna 发现和控制 DLNA 设备。
package dlna

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"karamas/core/cast"
	"karamas/core/media/server"
	"karamas/core/media/session"
	"karamas/core/model"
	"karamas/core/parallel"
	"karamas/core/settings"
	"karamas/core/sources"
)

var errSuperseded = errors.New("播放请求已过期")

// caster DLNA 投屏器。
type caster struct {
	cast.Unsupported
	device  *Device
	server  *server.Server
	options *settings.DLNA
	// notify 在设备自行暂停或恢复时调用。
	notify func()
	// commands 让发往设备的命令依次执行。
	commands parallel.Lock

	mu       sync.Mutex
	playback playback
	song     string
	// sequence 播放、停止和定位时递增，用于丢弃已被取代的操作。
	sequence uint64
	// loaded 设备正在使用的媒体会话，直连上游的单个文件没有会话。
	loaded *session.Session
	live   bool
	// preferred 用户选择的清晰度和取源方式；actual 当前歌曲实际使用的组合，尚未取源时为 nil，
	// 改选后到加载完成前是新的选择。
	preferred model.Choice
	actual    *model.Choice
}

// NewCaster 创建投屏器；srv 由引擎关闭。
func NewCaster(device *Device, srv *server.Server, options *settings.DLNA, preferred model.Choice, notify func()) cast.Caster {
	return &caster{device: device, server: srv, options: options, preferred: preferred, notify: notify, commands: parallel.NewLock()}
}

func (c *caster) Kind() cast.Kind { return cast.DLNA }

func (c *caster) Capabilities() cast.Capabilities {
	return cast.Capabilities{AbsoluteVolume: true, Seek: !c.Live()}
}

func (c *caster) Close() { c.server.Sessions.Clear() }

func (c *caster) PlaySong(ctx context.Context, song string) error {
	c.mu.Lock()
	c.playback.beginSong()
	c.song, c.live, c.actual = song, false, nil
	c.sequence++
	c.mu.Unlock()
	return c.reload(ctx, song, 0, "播放歌曲")
}

// reload 从 position 起重新加载歌曲。
func (c *caster) reload(ctx context.Context, song string, position int, reason string) error {
	sequence, mode := c.currentSequence(), c.options.Mode()
	return cast.LoadWithFallback(ctx, song, mode, func(allowed []model.Format) error {
		if c.currentSequence() != sequence {
			return errSuperseded
		}
		l := &load{caster: c, song: song, position: position, reason: reason, mode: mode, allowed: allowed, sequence: sequence}
		return l.run(ctx)
	})
}

func (c *caster) currentSequence() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sequence
}

// load 一次媒体加载。
type load struct {
	*caster
	song     string
	position int
	reason   string
	mode     model.Mode
	allowed  []model.Format
	sequence uint64
}

// source 准备好的、可以交给设备的媒体。
type source struct {
	uri    string
	mime   string
	choice model.Choice
	live   bool
	// session 设备直连上游的单个文件时为 nil。
	session *session.Session
	// proxied 媒体数据经本机转发；直连时本机最多只提供 HLS 清单。
	proxied bool
}

func (l *load) run(ctx context.Context) error {
	started := time.Now()
	l.mu.Lock()
	preferred := l.preferred
	l.mu.Unlock()
	current := l.server.Sessions.Activate(session.Request{
		Song:      l.song,
		Preferred: preferred,
		Allowed:   l.allowed,
		HLSDirect: l.mode.Direct() && slices.Contains(l.allowed, model.HLS) && sources.SupportsSplitTracks(l.song),
	})
	media, err := l.prepare(ctx, current)
	if err == nil && media.session == nil {
		// 设备直接读取上游，不再需要本机的媒体会话。
		defer current.Cancel()
	}
	if err != nil {
		current.Cancel()
		return err
	}
	if media.live {
		l.position = 0
	}
	prepared := time.Now()
	if err := l.commands.Lock(ctx); err != nil {
		return err
	}
	defer l.commands.Unlock()
	locked := time.Now()
	if current.Stopped() || !media.proxied && l.currentSequence() != l.sequence {
		return errSuperseded
	}
	// 设备原本可能没有在播放，停止失败不影响加载。
	_ = l.device.stop(ctx)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if current.Stopped() {
		return errSuperseded
	}
	if err := l.send(ctx, current, media); err != nil {
		return err
	}
	logger.Infof("DLNA 已重载媒体: reason=%s, quality=%s, start=%ds, total_ms=%d, preparation_ms=%d, transport_wait_ms=%d",
		l.reason, media.choice.Quality.Label(), l.position,
		time.Since(started).Milliseconds(), prepared.Sub(started).Milliseconds(), locked.Sub(prepared).Milliseconds())
	return nil
}

// prepare 取得设备要播放的地址。设备直连时，直播页面和 HLS 清单仍由本机提供。
func (l *load) prepare(ctx context.Context, current *session.Session) (*source, error) {
	direct := l.mode.Direct()
	if direct && !current.HLSDirect {
		media, err := l.prepareDirect(ctx, current)
		if !errors.Is(err, sources.ErrLivePage) {
			return media, err
		}
		direct = false
	}
	media, err := current.Prepare(ctx)
	if errors.Is(err, session.ErrStopped) {
		return nil, errSuperseded
	}
	if err != nil {
		return nil, l.failure("准备媒体", err)
	}
	s := &source{
		uri: l.server.URL(current.Path()), mime: media.MIME(), choice: current.Choice(),
		// 普通 m3u8 要读取清单后才知道是不是直播。
		live: current.Live(), session: current, proxied: !direct,
	}
	if direct {
		if s.uri, err = session.DirectURL(media, s.uri); err != nil {
			return nil, l.failure("准备媒体", err)
		}
		return s, nil
	}
	// 设备处理停止、设置地址和播放命令时并行预取起播位置。
	current.WarmSeek(l.position)
	return s, nil
}

func (l *load) prepareDirect(ctx context.Context, current *session.Session) (*source, error) {
	ctx, cancel := current.Bind(ctx)
	defer cancel()
	media, err := sources.ResolveDirect(ctx, l.song, current.Preferred, l.mode)
	if current.Stopped() {
		return nil, errSuperseded
	}
	if err != nil {
		return nil, err
	}
	if media.Duration > 0 {
		l.server.Sessions.Durations.Set(l.song, media.Duration)
	}
	s := &source{uri: media.URL, choice: media.Choice, live: media.Live}
	if media.Choice.Format == model.HLS {
		s.mime = session.MIMEHLS
	}
	return s, nil
}

// send 把媒体交给设备并起播，调用时持有命令锁。
func (l *load) send(ctx context.Context, current *session.Session, media *source) error {
	fetch := &l.server.Sessions.Fetch
	setting := "设置媒体地址"
	if media.proxied {
		fetch.Begin()
	} else {
		fetch.End()
		setting = "设置直连媒体地址"
	}
	if media.session == nil {
		l.mu.Lock()
		l.loaded = nil
		l.mu.Unlock()
	}
	rejected := func(step string, err error) error {
		err = l.failure(step, err)
		if media.live {
			return err
		}
		return &cast.RejectedError{Format: media.choice.Format, Err: err}
	}
	metadata := ""
	if media.mime != "" {
		metadata = Metadata(media.uri, media.uri, media.mime)
	}
	if err := l.device.setURI(ctx, media.uri, metadata); err != nil {
		return rejected(setting, err)
	}
	if current.Stopped() {
		return errSuperseded
	}
	if err := l.device.play(ctx, true); err != nil {
		return rejected("发送播放指令", err)
	}
	if media.proxied {
		fetch.Confirm()
	}
	l.mu.Lock()
	l.loaded, l.live = media.session, media.live
	l.mu.Unlock()
	if l.position > 0 {
		if err := l.device.seek(ctx, l.position); err != nil {
			return l.failure("恢复播放进度", err)
		}
	}
	l.mu.Lock()
	// 加载期间又改选时，保留新的选择。
	if l.preferred == current.Preferred {
		l.actual = &media.choice
	}
	l.playback.start(media.uri, l.position)
	l.mu.Unlock()
	return nil
}

// failure 为设备错误补上步骤和设备信息，并写入日志。
func (c *caster) failure(step string, err error) error {
	failed := fmt.Errorf("[DLNA] %s失败：设备=%s，设备地址=%s，错误=%w", step, c.device.Name, c.device.Location, err)
	if !errors.Is(err, context.Canceled) {
		logger.Warnf("%v", failed)
	}
	return failed
}

// command 依次执行一条设备命令，成功后更新本地进度。
func (c *caster) command(ctx context.Context, step string, send func(context.Context) error, position *int, playing *bool) error {
	if err := send(ctx); err != nil {
		return c.failure(step, err)
	}
	c.mu.Lock()
	c.playback.update(position, playing)
	c.mu.Unlock()
	return nil
}

func (c *caster) Resume(ctx context.Context) error {
	if err := c.commands.Lock(ctx); err != nil {
		return err
	}
	defer c.commands.Unlock()
	return c.command(ctx, "继续播放", func(ctx context.Context) error { return c.device.play(ctx, false) }, nil, new(true))
}

func (c *caster) Pause(ctx context.Context) error {
	if err := c.commands.Lock(ctx); err != nil {
		return err
	}
	defer c.commands.Unlock()
	return c.command(ctx, "暂停", c.device.pause, nil, new(false))
}

func (c *caster) Stop(ctx context.Context) error {
	c.nextSequence()
	if err := c.commands.Lock(ctx); err != nil {
		return err
	}
	defer c.commands.Unlock()
	err := c.command(ctx, "停止播放", c.device.stop, nil, new(false))
	// 停止接收端后取消直播会话，拒绝后续分片请求。
	if loaded := c.loadedSession(); loaded != nil && loaded.Live() {
		loaded.Cancel()
	}
	return err
}

func (c *caster) nextSequence() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sequence++
	return c.sequence
}

func (c *caster) loadedSession() *session.Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loaded
}

func (c *caster) Seek(ctx context.Context, seconds int) error {
	if c.Live() {
		return errors.New("直播暂不支持调整进度，请使用重新投屏回到直播")
	}
	sequence := c.nextSequence()
	if err := c.commands.Lock(ctx); err != nil {
		return err
	}
	defer c.commands.Unlock()
	// 等待期间又有新的定位或播放，只执行最后一次。
	if c.currentSequence() != sequence {
		return nil
	}
	interrupt := func() {}
	if loaded := c.loadedSession(); loaded != nil {
		if loaded.Stopped() {
			return errors.New("新曲目正在准备，尚不能定位")
		}
		interrupt = loaded.MarkStreams()
		loaded.WarmSeek(seconds)
	}
	started := time.Now()
	err := c.command(ctx, "定位", func(ctx context.Context) error { return c.device.seek(ctx, seconds) }, &seconds, nil)
	if err == nil {
		interrupt()
	}
	logger.Infof("原生 DLNA 定位指令返回: target=%ds, command_ms=%d, success=%t", seconds, time.Since(started).Milliseconds(), err == nil)
	return err
}

func (c *caster) Snapshot() (cast.Snapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.playback.timeline.Snapshot()
}

func (c *caster) FreezeProgress() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.playback.timeline.Freeze()
}

// Refresh 查询设备进度。命令执行期间的查询结果不可靠，直接跳过。
func (c *caster) Refresh(ctx context.Context) {
	if !c.commands.TryLock() {
		return
	}
	c.mu.Lock()
	revision, ok := c.playback.queryRevision()
	c.mu.Unlock()
	c.commands.Unlock()
	if !ok {
		return
	}
	at, err := c.device.position(ctx)
	if err != nil {
		_ = c.failure("查询进度", err)
		c.mu.Lock()
		c.playback.queryFailed(revision)
		c.mu.Unlock()
		return
	}
	if !c.commands.TryLock() {
		return
	}
	defer c.commands.Unlock()
	c.mu.Lock()
	changed := !c.live && c.playback.report(revision, at)
	c.mu.Unlock()
	if changed {
		c.notify()
	}
}

func (c *caster) Live() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.live
}

func (c *caster) MediaUnfetched() bool { return c.server.Sessions.Fetch.Unfetched() }

func (c *caster) SetVolume(ctx context.Context, volume int) error {
	if err := c.device.setVolume(ctx, min(max(volume, 0), 100)); err != nil {
		return c.failure("设置音量", err)
	}
	return nil
}

func (c *caster) Volume(ctx context.Context) (volume int, ok bool, err error) {
	if volume, ok, err = c.device.volume(ctx); err != nil {
		return 0, false, c.failure("查询音量", err)
	}
	return volume, ok, nil
}

func (c *caster) AudioDelay() (milliseconds int, ok bool) {
	loaded := c.loadedSession()
	if loaded == nil || loaded.Stopped() {
		return 0, false
	}
	return loaded.AudioDelay()
}

func (c *caster) SetAudioDelay(ctx context.Context, milliseconds int) error {
	previous, ok := c.AudioDelay()
	if !ok {
		return cast.ErrUnsupported
	}
	if previous == milliseconds {
		return nil
	}
	if c.options.Direct() && !c.Live() {
		return errors.New("请先开启媒体代理，再调整声音偏移")
	}
	at, ok := c.Snapshot()
	if !ok {
		return errors.New("尚未取得播放进度，请稍后再调整声音偏移")
	}
	sessions := c.server.Sessions
	if err := sessions.SetAudioDelay(milliseconds); err != nil {
		return err
	}
	if err := c.reload(ctx, c.currentSong(), at.Progress.Current, "声音偏移调整"); err != nil {
		_ = sessions.SetAudioDelay(previous)
		return err
	}
	if !at.Playing {
		return c.Pause(ctx)
	}
	return nil
}

func (c *caster) currentSong() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.song
}

// SetChoice 保存偏好；加载时的临时回退不覆盖偏好。
func (c *caster) SetChoice(choice model.Choice) (restore func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	previous, actual := c.preferred, c.actual
	c.preferred, c.actual = choice, &choice
	logger.Infof("切换 DLNA 清晰度偏好: %v -> %v", previous, choice)
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		// 等待加载期间又改选时，以后来的选择为准。
		if c.preferred == choice {
			c.preferred, c.actual = previous, actual
		}
	}
}

func (c *caster) ApplyChoice(ctx context.Context) error {
	song := c.currentSong()
	if song == "" {
		return nil
	}
	at, _ := c.Snapshot()
	return c.reload(ctx, song, at.Progress.Current, "清晰度切换")
}

func (c *caster) Quality() (model.Quality, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.actual != nil {
		return c.actual.Quality, true
	}
	return c.preferred.Quality, true
}

func (c *caster) Format() (model.Format, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.actual == nil {
		return "", false
	}
	return c.actual.Format, true
}
