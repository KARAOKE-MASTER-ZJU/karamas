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

// playTask 一次在途的起播，token 是它的播放版本。
type playTask struct {
	token   uint64
	ctx     context.Context
	cancel  context.CancelCauseFunc
	done    chan struct{}
	outcome Outcome
	err     error
}

// play 播放房间切换到的歌曲；设备已在播这首时不重复投屏。
func (e *Engine) play(song string) (Outcome, error) {
	e.gate.Lock()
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

// runPlayback 登记起播任务并等待结果。调用时持有 Gate 的锁，由本函数释放：
// 选定播放版本和登记任务之间不能换歌。
func (e *Engine) runPlayback(song string, token uint64, recast bool) (Outcome, error) {
	task := e.startPlayback(token, func(ctx context.Context) (Outcome, error) {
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
		if outcome == Played && err == nil {
			e.playing.Store(true)
		}
		e.notify()
		return outcome, err
	})
	e.gate.Unlock()
	if task == nil {
		return Superseded, nil
	}
	select {
	case <-task.done:
	case <-task.ctx.Done():
		// 已被接管或会话结束，不等设备响应。
	}
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	// 被取消的调用可能比接管者更晚收尾，只能清理自己的任务。
	if e.active != task {
		return Superseded, nil
	}
	e.active = nil
	if e.stopped() {
		return Superseded, nil
	}
	return task.outcome, task.err
}

// startPlayback 取消上一个起播并登记新任务；同版本的任务仍在进行时返回 nil。
func (e *Engine) startPlayback(token uint64, run func(context.Context) (Outcome, error)) *playTask {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	if e.stopped() {
		return nil
	}
	if e.active != nil {
		// 房间确认乐观切歌时，保留同版本的在途起播或重投。
		if e.active.token == token && !e.active.finished() {
			return nil
		}
		e.active.cancel(errSuperseded)
	}
	ctx, cancel := context.WithCancelCause(e.ctx)
	task := &playTask{token: token, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	e.active = task
	go func() {
		task.outcome, task.err = run(ctx)
		close(task.done)
		cancel(nil)
	}()
	return task
}

func (t *playTask) finished() bool {
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

// cancelPlayback 取消在途的起播。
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
		if !e.gate.PlaySucceeded(token, e.caster.Capabilities().HardwareProgress, time.Now()) {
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
func (e *Engine) sampleProgress(ctx context.Context) (int, int) {
	control, revision, song, ok := e.beginSample()
	if !ok {
		return -1, -1
	}
	live := e.caster.Live()
	snapshot, hasSnapshot := e.caster.Snapshot()
	progress := snapshot.Progress
	current, total := -1, -1
	var err error
	if !hasSnapshot {
		progress, err = e.caster.Progress(ctx)
	}
	if err == nil {
		current = progress.Current
		cached := e.durations.Get(song)
		switch {
		case live:
			// 接收端可能把直播回看窗口报成总时长，不能据此展示结束位置或自动切歌。
			total = 0
		case hasSnapshot && e.caster.Kind() != cast.DLNA && progress.Total > 0:
			total = progress.Total
		case cached > 0:
			total = cached
			if delay, ok := e.caster.AudioDelay(); ok {
				total += (max(delay, -delay) + 999) / 1000
			}
		default:
			total = progress.Total
		}
	}

	if !e.control.TryLock() {
		return -1, -1
	}
	defer e.control.Unlock()
	if e.revision != control || !e.playback.TryLock() {
		return -1, -1
	}
	defer e.playback.Unlock()
	e.gate.Lock()
	defer e.gate.Unlock()
	if e.stopped() {
		return -1, -1
	}
	// 过滤、判断末尾和切歌在同一把锁内完成，旧采样不会在新的播放开始后触发切歌。
	current, total = e.gate.Filter(revision, current, total)
	if e.shouldAdvance(live, snapshot, hasSnapshot, current, total) {
		logger.Infof("歌曲即将结束，启动一次自动切歌任务")
		e.caster.FreezeProgress()
		if next := e.playlist.AdvanceLocked(e.ctx); next != nil {
			go e.play(next.URL)
		}
	}
	return current, total
}

// beginSample 记下查询之前的控制计数、播放版本和歌曲；控制命令或起播进行中时放弃采样。
func (e *Engine) beginSample() (control, revision uint64, song string, ok bool) {
	if !e.control.TryLock() {
		return
	}
	defer e.control.Unlock()
	if !e.playback.TryLock() {
		return
	}
	defer e.playback.Unlock()
	e.gate.Lock()
	defer e.gate.Unlock()
	current := e.gate.Song()
	if e.stopped() || current == nil {
		return
	}
	return e.revision, e.gate.Revision(), current.URL, true
}

// shouldAdvance 判断是否自动切歌。交互结束后再判断末尾，正常播放时保留提前切歌的余量。
func (e *Engine) shouldAdvance(live bool, snapshot cast.Snapshot, hasSnapshot bool, current, total int) bool {
	switch {
	case live || !e.caster.CanAutoAdvance():
		return false
	case hasSnapshot && snapshot.Ended != nil && *snapshot.Ended:
		return current >= 0 && total > 0 && e.gate.ObserveFinished()
	case hasSnapshot && !snapshot.Playing:
		return false
	default:
		return e.gate.ObserveProgress(current, total)
	}
}
