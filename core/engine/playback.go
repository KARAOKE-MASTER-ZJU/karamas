package engine

import (
	"context"
	"errors"
	"time"

	"karamas/core/bilibili"
	"karamas/core/cast"
)

// recastTimeout 给 YouTube 解析和 DASH 冷启动留出时间。
const recastTimeout = 120 * time.Second

var errRecastTimeout = errors.New("重新投屏超时")

// Outcome 一次播放请求的正常结果，失败以错误返回。
type Outcome string

const (
	// Played 设备已确认播放。
	Played        Outcome = "played"
	NoCurrentSong Outcome = "noCurrentSong"
	// Superseded 后续的切歌或重投已接管播放。
	Superseded Outcome = "superseded"
)

// playTask 一次在途的起播或清晰度切换，token 是它的播放版本。
type playTask struct {
	token  uint64
	cancel context.CancelCauseFunc
}

// play 播放房间切换到的歌曲；设备已在播这首时不重复投屏。
func (e *Engine) play(song string) (Outcome, error) {
	e.gate.Lock()
	if e.gate.Halted() {
		// 提前换的歌还在起播时停止了投屏，点歌台随后确认的仍是这首，保持停止。
		e.gate.Unlock()
		return Superseded, nil
	}
	if e.gate.Confirmed(song) {
		e.gate.Unlock()
		return Played, nil
	}
	token, ok := e.gate.PlayToken(song)
	if !ok {
		e.gate.Unlock()
		return Superseded, nil
	}
	return e.runPlayback(song, token, false)
}

// Recast 重新投屏设备当前的歌曲，不触发房间刷新。
func (e *Engine) Recast() (Outcome, error) {
	e.gate.Lock()
	song, token, ok := e.gate.BeginRecast()
	if !ok {
		e.gate.Unlock()
		logger.Infof("跳过重新投屏，当前没有歌曲")
		return NoCurrentSong, nil
	}
	return e.runPlayback(song, token, true)
}

// runPlayback 登记起播任务并执行，被后来的请求接管时返回 Superseded。
// 调用时持有 Gate 的锁，由本函数释放：选定播放版本和登记任务之间不能换歌。
func (e *Engine) runPlayback(song string, token uint64, recast bool) (Outcome, error) {
	ctx, finish := e.beginPlayback(token)
	e.gate.Unlock()
	defer finish()
	// 排队等锁也属于本次起播，后来的请求可以取消它。
	if err := e.playback.Lock(ctx); err != nil {
		return Superseded, nil
	}
	defer e.playback.Unlock()
	if recast {
		logger.Infof("开始重新投屏，曲目=%s，播放版本=%d", song, token)
		timeout, cancel := context.WithTimeoutCause(ctx, recastTimeout, errRecastTimeout)
		defer cancel()
		ctx = timeout
	} else {
		logger.Infof("通知设备准备拉取路径: %s", song)
	}
	e.prepareDuration(ctx, song)
	outcome, err := e.playAndConfirm(ctx, song, token)
	if outcome == Played {
		e.playing.Store(true)
	}
	e.notify()
	return outcome, err
}

// reload 按保存的清晰度重新加载正在播放的歌曲。加载期间停止、换歌或重投会取消它，不算失败。
// 调用时持有 Gate 的锁，由本函数释放。
func (e *Engine) reload() error {
	// 播放版本没有变化，先取消上一次切换，否则会被当成同一个任务。
	e.cancelPlayback()
	token := e.gate.Revision()
	ctx, finish := e.beginPlayback(token)
	e.gate.Unlock()
	defer finish()
	if err := e.playback.Lock(ctx); err != nil {
		return nil
	}
	defer e.playback.Unlock()
	e.gate.Lock()
	revision := e.gate.Revision()
	e.gate.Unlock()
	if revision != token {
		return nil
	}
	err := e.caster.ApplyChoice(ctx)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// beginPlayback 取消上一个起播并登记新任务。会话已结束，或同版本的任务仍在进行时，返回已取消的 ctx。
func (e *Engine) beginPlayback(token uint64) (ctx context.Context, finish func()) {
	ctx, cancel := context.WithCancelCause(e.ctx)
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	if e.active != nil {
		// 房间确认乐观切歌时，保留同版本的在途起播或重投。
		if e.active.token == token {
			cancel(errSuperseded)
			return ctx, func() {}
		}
		e.active.cancel(errSuperseded)
	}
	task := &playTask{token, cancel}
	e.active = task
	return ctx, func() {
		cancel(nil)
		e.activeMu.Lock()
		defer e.activeMu.Unlock()
		// 被取消的任务可能比接管者更晚收尾，只能清理自己。
		if e.active == task {
			e.active = nil
		}
	}
}

// starting 报告是否正在起播当前歌曲，不含停止投屏后即将作废的任务。调用时持有 Gate 的锁。
func (e *Engine) starting() bool {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	return e.active != nil && e.active.token == e.gate.Revision()
}

// cancelPlayback 取消在途的起播或清晰度切换。
func (e *Engine) cancelPlayback() {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	if e.active != nil {
		e.active.cancel(errSuperseded)
		e.active = nil
	}
}

// prepareDuration 起播前记下 B 站分 P 的时长，设备报告的总时长不总是可信。
func (e *Engine) prepareDuration(ctx context.Context, song string) {
	video, err := bilibili.ParseVideo(song)
	if err != nil || video.String() != song {
		return
	}
	parts, err := bilibili.Parts(ctx, video.BVID)
	if err != nil || video.Page >= len(parts) || parts[video.Page].Duration <= 0 {
		return
	}
	e.durations.Set(song, parts[video.Page].Duration)
}

func (e *Engine) playAndConfirm(ctx context.Context, song string, token uint64) (Outcome, error) {
	e.gate.Lock()
	revision := e.gate.Revision()
	e.gate.Unlock()
	if revision != token {
		logger.Warnf("投屏前播放版本已变化，请求曲目=%s，请求版本=%d，当前版本=%d", song, token, revision)
		return Superseded, nil
	}
	err := e.caster.PlaySong(ctx, song)
	if errors.Is(context.Cause(ctx), errRecastTimeout) {
		logger.Warnf("重新投屏超时")
		err = errRecastTimeout
	} else if ctx.Err() != nil {
		return Superseded, nil
	}

	e.gate.Lock()
	defer e.gate.Unlock()
	if err == nil {
		if !e.gate.PlaySucceeded(token) {
			logger.Warnf("设备已响应，播放确认已失效，请求曲目=%s，请求版本=%d，当前版本=%d", song, token, e.gate.Revision())
			return Superseded, nil
		}
		return Played, nil
	}
	if e.gate.Revision() != token {
		return Superseded, nil
	}
	if e.caster.Kind() == cast.Local {
		e.gate.PlayFailed(token)
	}
	logger.Warnf("投屏失败：曲目=%s，错误=%v", song, err)
	if errors.Is(err, cast.ErrUnsupported) {
		err = errors.New("当前设备不支持播放这首歌")
	}
	return "", err
}

// sampleProgress 采样一次进度并判断是否自动切歌，返回过滤后的进度；不可信时返回 -1。
// 控制命令或起播进行中时跳过。
func (e *Engine) sampleProgress() (current, total int) {
	if !e.control.TryLock() {
		return -1, -1
	}
	defer e.control.Unlock()
	if !e.playback.TryLock() {
		return -1, -1
	}
	defer e.playback.Unlock()
	// 过滤、判断末尾和切歌在同一把锁内完成，换歌不会插在中间。
	e.gate.Lock()
	defer e.gate.Unlock()
	song := e.gate.Song()
	if e.stopped() || song == nil {
		return -1, -1
	}
	live := e.caster.Live()
	snapshot, _ := e.caster.Snapshot()
	current, total = snapshot.Progress.Current, snapshot.Progress.Total
	if live {
		// 接收端可能把直播回看窗口报成总时长，不能据此展示结束位置或自动切歌。
		total = 0
	} else if cached := e.durations.Get(song.URL); cached > 0 && (total <= 0 || e.caster.Kind() == cast.DLNA) {
		total = cached
		if delay, ok := e.caster.AudioDelay(); ok {
			total += (max(delay, -delay) + 999) / 1000
		}
	}
	current, total = e.gate.Filter(current, total)
	if e.shouldAdvance(live, snapshot, current, total) {
		logger.Infof("歌曲即将结束，启动一次自动切歌任务")
		e.caster.FreezeProgress()
		if next := e.playlist.AdvanceLocked(e.ctx); next != nil {
			go e.play(next.URL)
		}
	}
	return current, total
}

// shouldAdvance 判断是否自动切歌。交互结束后再判断末尾，正常播放时保留提前切歌的余量。
func (e *Engine) shouldAdvance(live bool, snapshot cast.Snapshot, current, total int) bool {
	switch {
	case live || !e.caster.CanAutoAdvance():
		return false
	case snapshot.Ended != nil && *snapshot.Ended:
		return current >= 0 && total > 0 && e.gate.ObserveFinished()
	case !snapshot.Playing:
		return false
	default:
		return e.gate.ObserveProgress(current, total)
	}
}
