package engine

import (
	"context"
	"errors"

	"karamas/core/cast"
	"karamas/core/cast/local"
	"karamas/core/model"
	"karamas/core/playlist"
)

// State 当前会话的播放状态。读取时不查询设备，也不触发切歌。
type State struct {
	Song *playlist.Song
	Room playlist.State
	// Current、Total 未取得有效值时为 -1。
	Current, Total int
	Playing        bool
	// CastStopped 已停止投屏，等待重新投屏或换歌恢复。
	CastStopped bool
	Live        bool
	// Volume 设备不支持绝对音量时为 -1。
	Volume int
	// Quality、Format 未知时为 nil。
	Quality *model.Quality
	Format  *model.Format
	// Danmaku、AudioDelay 设备或当前媒体不支持时为 nil。
	Danmaku    *bool
	AudioDelay *int
	// MediaUnfetched 开着反代投出去后，设备迟迟没有从本机取媒体。
	MediaUnfetched bool
	Capabilities   cast.Capabilities
}

func optional[T any](value T, ok bool) *T {
	if !ok {
		return nil
	}
	return &value
}

// progressLocked 返回可展示的进度，调用方须持有 Gate 的锁。
func (e *Engine) progressLocked() (current, total int) {
	if e.stopped() {
		return -1, -1
	}
	current, total = e.gate.Progress()
	if e.gate.Halted() {
		current = -1
	}
	return current, total
}

// State 读取播放状态。
func (e *Engine) State() State {
	// 与歌单更新使用同一把锁，避免新歌信息配上上一首的进度。
	e.gate.Lock()
	defer e.gate.Unlock()
	halted := e.gate.Halted()
	current, total := e.progressLocked()
	if total <= 0 {
		total = -1
	}
	volume, ok := e.Volume()
	if !ok {
		volume = -1
	}
	return State{
		Song:           e.gate.Song(),
		Room:           e.playlist.State(),
		Current:        current,
		Total:          total,
		Playing:        !halted && e.Playing(),
		CastStopped:    halted,
		Live:           e.caster.Live(),
		Volume:         volume,
		Quality:        optional(e.caster.Quality()),
		Format:         optional(e.caster.Format()),
		Danmaku:        optional(e.caster.Danmaku()),
		AudioDelay:     optional(e.caster.AudioDelay()),
		MediaUnfetched: !halted && e.caster.MediaUnfetched(),
		Capabilities:   e.caster.Capabilities(),
	}
}

func (e *Engine) refreshPlayback(ctx context.Context) {
	before := e.Playing()
	e.caster.Refresh(ctx)
	// 用户在设备上暂停或恢复时没有控制命令，由查询结果补一次上报。
	if e.Playing() != before {
		e.notify()
	}
}

// ReportLocal 接收本机播放器的操作确认和真实进度；不属于当前会话的消息返回 false。
func (e *Engine) ReportLocal(ctx context.Context, report local.Report) (bool, error) {
	player, ok := e.caster.(*local.Caster)
	if !ok {
		return false, errors.New("当前会话不是本机播放")
	}
	// 控制命令可能持有 control 等待确认，确认回包不能再等待同一把锁。
	if report.Acknowledged {
		return player.Report(report)
	}
	ctx, cancel := e.bind(ctx)
	defer cancel()
	// 原生控件的状态回传与进度采样串行，防止旧的末尾进度触发切歌。
	if err := e.control.Lock(ctx); err != nil {
		return false, nil
	}
	defer e.control.Unlock()
	wasPlaying, wasVolume := e.playing.Load(), int(e.volume.Load())
	if ok, err := player.Report(report); err != nil || !ok {
		return false, err
	}
	e.revision++
	failed := report.Error != nil
	settled := !report.Seeking && !failed
	playing := !report.Paused && !report.Ended && !failed
	volume := clampVolume(report.Volume)
	if report.Muted {
		volume = 0
	}
	e.volume.Store(int32(volume))
	e.playing.Store(playing)

	e.gate.Lock()
	if playing && settled {
		e.gate.ConfirmResume()
	}
	if settled {
		e.gate.SeekSucceeded(e.gate.Revision(), max(int(report.Current), 0))
	}
	e.gate.Unlock()
	// 本机播放器的暂停、拖动、音量调整和结束没有走控制命令，这里补一次上报。
	if playing != wasPlaying || report.Seeking || report.Ended || failed || volume != wasVolume {
		e.notify()
	}
	return true, nil
}
