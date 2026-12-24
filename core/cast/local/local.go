// Package local 把播放命令交给本机播放器，媒体由回环 HTTP 服务提供。
package local

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"karamas/core/cast"
	"karamas/core/media/server"
	"karamas/core/media/session"
	"karamas/core/model"
	"karamas/core/parallel"
)

// Action 发给播放器的操作，字段按 Kind 取用，JSON 字段名与页面约定一致。
type Action struct {
	// Kind loading、load、play、pause、seek、volume、stop 或 error。
	Kind string `json:"kind"`

	URL       string             `json:"url,omitempty"`
	MediaType session.PlayerType `json:"mediaType,omitempty"`
	FileSize  *int64             `json:"filesize,omitempty"`
	Live      *bool              `json:"live,omitempty"`
	Position  *int               `json:"position,omitempty"`
	Playing   *bool              `json:"playing,omitempty"`
	Volume    *int               `json:"volume,omitempty"`
	Muted     *bool              `json:"muted,omitempty"`

	Seconds *int   `json:"seconds,omitempty"`
	Value   *int   `json:"value,omitempty"`
	Message string `json:"message,omitempty"`
}

// Command 发给播放器的一条命令。
type Command struct {
	SessionID string `json:"sessionId"`
	CommandID uint64 `json:"commandId"`
	Action    Action `json:"action"`
}

// Report 播放器回传的状态。
type Report struct {
	SessionID string  `json:"sessionId"`
	CommandID uint64  `json:"commandId"`
	Current   float64 `json:"currentSecs"`
	Total     float64 `json:"totalSecs"`
	Live      bool    `json:"live"`
	Paused    bool    `json:"paused"`
	// Seeking 媒体正在定位，或用户尚未松开进度条。
	Seeking bool `json:"seeking"`
	Muted   bool `json:"muted"`
	Ended   bool `json:"ended"`
	Volume  int  `json:"volume"`
	// Acknowledged 操作完成的确认；周期状态不能替代操作确认。
	Acknowledged bool    `json:"acknowledged"`
	Error        *string `json:"error"`
}

const (
	commandTimeout = 30 * time.Second
	// reportLifetime 超过这个时间没有新状态，就不再当作正在播放。
	reportLifetime = 5 * time.Second
)

var (
	errClosed      = errors.New("本地播放会话已关闭")
	errTimeout     = errors.New("本地播放器响应超时，请重试")
	errNoProgress  = errors.New("尚未取得播放进度，请稍后再调整声音偏移")
	errLiveSeek    = errors.New("直播暂不支持调整进度，请使用重新播放回到直播")
	errInvalidData = errors.New("本地播放状态无效")
)

// Caster 本机播放投屏器。
type Caster struct {
	cast.Unsupported
	server    *server.Server
	send      func(Command) error
	sessionID string
	// control 让播放器命令依次执行，等到确认后再发下一条。
	control parallel.Lock

	mu        sync.Mutex
	commandID uint64
	// pending 等待当前命令的确认，没有等待者时为 nil。
	pending    chan error
	report     *Report
	reportedAt time.Time
	closed     bool
	song       string
	live       bool
	preferred  model.Choice
	actual     *model.Choice
	volume     int
	muted      bool
}

// NewCaster 创建本机播放投屏器，send 把命令交给宿主的播放器；srv 由引擎关闭。
func NewCaster(srv *server.Server, preferred model.Choice, send func(Command) error) *Caster {
	return &Caster{server: srv, send: send, sessionID: rand.Text(), control: parallel.NewLock(), preferred: preferred, volume: 100}
}

func (c *Caster) Kind() cast.Kind { return cast.Local }

func (c *Caster) Capabilities() cast.Capabilities {
	return cast.Capabilities{AbsoluteVolume: true, Seek: !c.Live()}
}

// next 生成下一条命令，调用时持有 mu。
func (c *Caster) next(action Action) Command {
	c.commandID++
	return Command{SessionID: c.sessionID, CommandID: c.commandID, Action: action}
}

// command 发出命令并等待播放器确认，调用时持有 control。
func (c *Caster) command(ctx context.Context, action Action) error {
	done := make(chan error, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errClosed
	}
	c.pending = done
	command := c.next(action)
	c.mu.Unlock()

	err := c.send(command)
	if err == nil {
		timeout := time.NewTimer(commandTimeout)
		defer timeout.Stop()
		select {
		case err = <-done:
		case <-timeout.C:
			err = errTimeout
		case <-ctx.Done():
			err = context.Cause(ctx)
		}
	}

	c.mu.Lock()
	c.pending = nil
	if err != nil {
		c.report = nil
	}
	expired := err == errTimeout && !c.closed
	if expired {
		// 换用新的命令编号，迟到的确认不再生效。
		command = c.next(Action{Kind: "error", Message: "本地播放器响应超时，请重新播放。"})
	}
	c.mu.Unlock()
	if expired {
		_ = c.send(command)
	}
	return err
}

// run 取得 control 后发出一条命令。
func (c *Caster) run(ctx context.Context, action Action) error {
	if err := c.control.Lock(ctx); err != nil {
		return err
	}
	defer c.control.Unlock()
	return c.command(ctx, action)
}

// load 加载歌曲，调用时持有 control。播放器拒绝媒体时换用其他取源方式。
func (c *Caster) load(ctx context.Context, song string, position int, playing bool) error {
	c.mu.Lock()
	c.song, c.live, c.report = song, false, nil
	preferred, volume, muted := c.preferred, c.volume, c.muted
	c.mu.Unlock()
	return cast.LoadWithFallback(ctx, song, model.LocalMode(), func(allowed []model.Format) error {
		if err := c.command(ctx, Action{Kind: "loading"}); err != nil {
			return err
		}
		current := c.server.Sessions.Activate(session.Request{Song: song, Preferred: preferred, Allowed: allowed, Local: true})
		media, err := current.Prepare(ctx)
		if err != nil {
			current.Cancel()
			err = fmt.Errorf("准备本地视频失败：%w", err)
			_ = c.command(ctx, Action{Kind: "error", Message: err.Error()})
			return err
		}
		live := current.Live()
		c.mu.Lock()
		c.live = live
		c.mu.Unlock()
		start := position
		if live {
			start = 0
		}
		action := Action{
			Kind: "load", URL: c.server.URL(current.Path()), MediaType: media.Player(),
			Live: &live, Position: &start, Playing: &playing, Volume: &volume, Muted: &muted,
		}
		if size, ok := session.FLVSize(media); ok {
			action.FileSize = &size
		}
		if err := c.command(ctx, action); err != nil {
			if live || current.Stopped() {
				return err
			}
			return &cast.RejectedError{Format: current.Choice().Format, Err: err}
		}
		c.mu.Lock()
		// 加载期间又改选时，保留新的选择。
		if c.preferred == preferred {
			c.actual = new(current.Choice())
		}
		c.mu.Unlock()
		return nil
	})
}

// Report 接收播放器状态；不属于当前会话或已过期时返回 false。
func (c *Caster) Report(r Report) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || r.SessionID != c.sessionID || r.CommandID != c.commandID {
		return false, nil
	}
	valid := func(seconds float64) bool { return seconds >= 0 && seconds <= math.MaxInt32 }
	if !valid(r.Current) || !valid(r.Total) || r.Volume < 0 || r.Volume > 100 {
		return false, errInvalidData
	}
	if r.Acknowledged && c.pending != nil {
		var err error
		if r.Error != nil {
			err = errors.New(*r.Error)
		}
		c.pending <- err
		c.pending = nil
	}
	c.volume, c.muted, c.live = r.Volume, r.Muted, r.Live
	c.report, c.reportedAt = &r, time.Now()
	return true, nil
}

// fresh 返回当前命令仍有效的状态，调用时持有 mu。
func (c *Caster) fresh() *Report {
	if c.closed || c.report == nil || c.report.CommandID != c.commandID || c.report.Error != nil || time.Since(c.reportedAt) >= reportLifetime {
		return nil
	}
	return c.report
}

func (r *Report) playing() bool { return !r.Paused && !r.Ended }

func (c *Caster) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed, c.report = true, nil
	if c.pending != nil {
		c.pending <- errClosed
		c.pending = nil
	}
	command := c.next(Action{Kind: "stop"})
	c.mu.Unlock()
	_ = c.send(command)
	c.server.Sessions.Clear()
}

func (c *Caster) PlaySong(ctx context.Context, song string) error {
	if err := c.control.Lock(ctx); err != nil {
		return err
	}
	defer c.control.Unlock()
	c.mu.Lock()
	c.actual = nil
	c.mu.Unlock()
	return c.load(ctx, song, 0, true)
}

func (c *Caster) Resume(ctx context.Context) error { return c.run(ctx, Action{Kind: "play"}) }
func (c *Caster) Pause(ctx context.Context) error  { return c.run(ctx, Action{Kind: "pause"}) }

func (c *Caster) Stop(ctx context.Context) error {
	if err := c.control.Lock(ctx); err != nil {
		return err
	}
	defer c.control.Unlock()
	c.mu.Lock()
	song := c.song
	c.song = ""
	c.mu.Unlock()
	if song == "" {
		return nil
	}
	c.server.Sessions.Clear()
	return c.command(ctx, Action{Kind: "stop"})
}

func (c *Caster) Seek(ctx context.Context, seconds int) error {
	if c.Live() {
		return errLiveSeek
	}
	return c.run(ctx, Action{Kind: "seek", Seconds: &seconds})
}

func (c *Caster) Snapshot() (cast.Snapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.fresh()
	if r == nil {
		return cast.Snapshot{}, true
	}
	return cast.Snapshot{
		Progress: cast.Progress{Current: int(r.Current), Total: int(r.Total)},
		Playing:  r.playing(),
		Ended:    new(r.Ended),
	}, true
}

func (c *Caster) CanAutoAdvance() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.fresh()
	return r != nil && !r.Seeking
}

func (c *Caster) Live() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.live
}

func (c *Caster) SetVolume(ctx context.Context, volume int) error {
	return c.run(ctx, Action{Kind: "volume", Value: new(min(max(volume, 0), 100))})
}

// Volume 返回有效音量，静音时为 0。
func (c *Caster) Volume(context.Context) (volume int, ok bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.muted {
		return 0, true, nil
	}
	return c.volume, true, nil
}

func (c *Caster) AudioDelay() (milliseconds int, ok bool) {
	current := c.server.Sessions.Current()
	if current == nil {
		return 0, false
	}
	return current.AudioDelay()
}

func (c *Caster) SetAudioDelay(ctx context.Context, milliseconds int) error {
	if err := c.control.Lock(ctx); err != nil {
		return err
	}
	defer c.control.Unlock()
	previous, ok := c.AudioDelay()
	if !ok {
		return cast.ErrUnsupported
	}
	if previous == milliseconds {
		return nil
	}
	c.mu.Lock()
	song, at := c.song, c.fresh()
	c.mu.Unlock()
	if at == nil {
		return errNoProgress
	}
	if song == "" {
		return cast.ErrUnsupported
	}
	if err := c.server.Sessions.SetAudioDelay(milliseconds); err != nil {
		return err
	}
	if err := c.load(ctx, song, int(at.Current), at.playing()); err != nil {
		_ = c.server.Sessions.SetAudioDelay(previous)
		return err
	}
	return nil
}

func (c *Caster) SetChoice(choice model.Choice) (restore func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	previous, actual := c.preferred, c.actual
	c.preferred, c.actual = choice, &choice
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		// 等待加载期间又改选时，以后来的选择为准。
		if c.preferred == choice {
			c.preferred, c.actual = previous, actual
		}
	}
}

// ApplyChoice 重新加载时保持原来的播放或暂停状态。
func (c *Caster) ApplyChoice(ctx context.Context) error {
	if err := c.control.Lock(ctx); err != nil {
		return err
	}
	defer c.control.Unlock()
	c.mu.Lock()
	song, position, playing := c.song, 0, false
	if at := c.fresh(); at != nil {
		position, playing = int(at.Current), at.playing()
	}
	c.mu.Unlock()
	if song == "" {
		return nil
	}
	return c.load(ctx, song, position, playing)
}

func (c *Caster) Quality() (model.Quality, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.actual != nil {
		return c.actual.Quality, true
	}
	return c.preferred.Quality, true
}

func (c *Caster) Format() (model.Format, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.actual == nil {
		return "", false
	}
	return c.actual.Format, true
}
