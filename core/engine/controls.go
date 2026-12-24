package engine

import (
	"context"

	"karamas/core/cast"
	"karamas/core/model"
	"karamas/core/sources"
)

// RefreshPlaylist 立即同步房间歌单，沿用后台同步的切歌规则。
func (e *Engine) RefreshPlaylist(ctx context.Context) error {
	ctx, cancel := e.command(ctx)
	defer cancel()
	return e.playlist.Refresh(ctx)
}

// SwitchSong 等待点歌台确认切到下一首或上一首，设备播放由后续歌单同步处理。
func (e *Engine) SwitchSong(ctx context.Context, next bool) error {
	ctx, cancel := e.command(ctx)
	defer cancel()
	if err := e.control.Lock(ctx); err != nil {
		return err
	}
	defer e.control.Unlock()
	if err := e.playlist.SwitchSong(ctx, next); err != nil {
		return err
	}
	e.notify()
	return nil
}

// Seek 跳转到指定秒数。
func (e *Engine) Seek(ctx context.Context, seconds int) error {
	ctx, cancel := e.command(ctx)
	defer cancel()
	if err := e.control.Lock(ctx); err != nil {
		return err
	}
	defer e.control.Unlock()
	e.gate.Lock()
	halted, revision := e.gate.Halted(), e.gate.Revision()
	e.gate.Unlock()
	if halted {
		return errHalted
	}
	if err := e.caster.Seek(ctx, seconds); err != nil {
		return err
	}
	e.gate.Lock()
	e.gate.SeekSucceeded(revision, seconds)
	e.gate.Unlock()
	e.notify()
	return nil
}

// Playing 报告当前是否在播放，投屏器有快照时以快照为准。
func (e *Engine) Playing() bool {
	if snapshot, ok := e.caster.Snapshot(); ok {
		return snapshot.Playing
	}
	return e.playing.Load()
}

// SetPlaying 恢复或暂停播放，返回操作后的状态。停止投屏后恢复会重新投屏当前歌曲。
func (e *Engine) SetPlaying(ctx context.Context, playing bool) (bool, error) {
	return e.setPlaying(ctx, func() bool { return playing })
}

// TogglePause 切换播放和暂停，返回操作后的状态。
func (e *Engine) TogglePause(ctx context.Context) (bool, error) {
	return e.setPlaying(ctx, func() bool { return e.halted() || !e.Playing() })
}

// setPlaying 与起播串行，避免播放确认覆盖刚完成的暂停；target 在取得锁后求值。
func (e *Engine) setPlaying(ctx context.Context, target func() bool) (bool, error) {
	ctx, cancel := e.command(ctx)
	defer cancel()
	if err := e.playback.Lock(ctx); err != nil {
		return false, err
	}
	playing := target()
	if e.halted() {
		e.playback.Unlock()
		if !playing {
			return false, nil
		}
		outcome, err := e.Recast()
		return outcome == Played, err
	}
	defer e.playback.Unlock()
	if err := e.control.Lock(ctx); err != nil {
		return false, err
	}
	defer e.control.Unlock()
	// 本地状态可能过期，始终向设备发送明确命令。
	var err error
	if playing {
		err = e.caster.Resume(ctx)
	} else {
		err = e.caster.Pause(ctx)
	}
	if err != nil {
		return false, err
	}
	e.playing.Store(playing)
	if playing && e.caster.Kind() == cast.Local {
		e.gate.Lock()
		e.gate.ConfirmResume()
		e.gate.Unlock()
	}
	e.notify()
	return playing, nil
}

// StopCasting 停止向设备投屏并保持连接，停止期间不自动切歌。
func (e *Engine) StopCasting(ctx context.Context) error {
	ctx, cancel := e.command(ctx)
	defer cancel()
	e.cancelPlayback()
	if err := e.playback.Lock(ctx); err != nil {
		return err
	}
	defer e.playback.Unlock()
	if err := e.control.Lock(ctx); err != nil {
		return err
	}
	defer e.control.Unlock()
	if err := e.caster.Stop(ctx); err != nil {
		return err
	}
	e.gate.Lock()
	e.gate.Halt()
	e.gate.Unlock()
	e.playing.Store(false)
	e.notify()
	return nil
}

// Volume 返回当前音量；设备不支持绝对音量时 ok 为 false。
func (e *Engine) Volume() (volume int, ok bool) {
	return int(e.volume.Load()), e.caster.Capabilities().AbsoluteVolume
}

// SetVolume 设置绝对音量，返回设置后的值。
func (e *Engine) SetVolume(ctx context.Context, volume int) (int, error) {
	volume = clampVolume(volume)
	err := e.withVolume(ctx, func(ctx context.Context) error { return e.applyVolume(ctx, volume) })
	return volume, err
}

// ChangeVolume 相对调节音量；设备支持绝对音量时换算成目标值。
func (e *Engine) ChangeVolume(ctx context.Context, delta int) error {
	return e.withVolume(ctx, func(ctx context.Context) error {
		if e.caster.Capabilities().AbsoluteVolume {
			return e.applyVolume(ctx, clampVolume(int(e.volume.Load())+delta))
		}
		return e.caster.ChangeVolume(ctx, delta)
	})
}

func clampVolume(volume int) int { return min(max(volume, 0), 100) }

func (e *Engine) withVolume(ctx context.Context, apply func(context.Context) error) error {
	ctx, cancel := e.command(ctx)
	defer cancel()
	if err := e.volumeControl.Lock(ctx); err != nil {
		return err
	}
	defer e.volumeControl.Unlock()
	if err := apply(ctx); err != nil {
		return err
	}
	e.notify()
	return nil
}

func (e *Engine) applyVolume(ctx context.Context, volume int) error {
	if err := e.caster.SetVolume(ctx, volume); err != nil {
		return err
	}
	e.volume.Store(int32(volume))
	return nil
}

// refreshVolume 查询设备音量。查询和设置串行，防止旧查询覆盖刚设置的音量。
func (e *Engine) refreshVolume(ctx context.Context) {
	if !e.caster.Capabilities().AbsoluteVolume || e.volumeControl.Lock(ctx) != nil {
		return
	}
	defer e.volumeControl.Unlock()
	volume, ok, err := e.caster.Volume(ctx)
	if err != nil || !ok {
		return
	}
	volume = clampVolume(volume)
	// 默认以本地设置的音量为准，设备读回变化时才采信：
	// 有的设备 SetVolume 生效，GetVolume 却一直回同一个旧值。
	if e.lastVolume == volume {
		return
	}
	e.lastVolume = volume
	if e.volume.Swap(int32(volume)) != int32(volume) {
		e.notify()
	}
}

// SetAudioDelay 应用声音偏移并返回生效值，媒体重载期间暂停采样和自动切歌。
func (e *Engine) SetAudioDelay(ctx context.Context, milliseconds int) (int, error) {
	ctx, cancel := e.command(ctx)
	defer cancel()
	// 与起播、暂停保持相同的加锁顺序。
	if err := e.playback.Lock(ctx); err != nil {
		return 0, err
	}
	defer e.playback.Unlock()
	if err := e.control.Lock(ctx); err != nil {
		return 0, err
	}
	defer e.control.Unlock()
	if err := e.caster.SetAudioDelay(ctx, milliseconds); err != nil {
		return 0, err
	}
	e.notify()
	actual, ok := e.caster.AudioDelay()
	if !ok {
		return 0, cast.ErrUnsupported
	}
	return actual, nil
}

// SetDanmaku 设置弹幕开关，返回设置后的状态。
func (e *Engine) SetDanmaku(ctx context.Context, on bool) (bool, error) {
	ctx, cancel := e.command(ctx)
	defer cancel()
	if err := e.caster.SetDanmaku(ctx, on); err != nil {
		return false, err
	}
	e.notify()
	return on, nil
}

// SetQuality 小电视通过协议设置清晰度。
func (e *Engine) SetQuality(ctx context.Context, quality model.Quality) error {
	ctx, cancel := e.command(ctx)
	defer cancel()
	if err := e.caster.SetQuality(ctx, quality); err != nil {
		return err
	}
	e.notify()
	return nil
}

// SetChoice 同时切换清晰度和取源方式，返回生效后的选项。
func (e *Engine) SetChoice(ctx context.Context, choice model.Choice) (model.Choice, error) {
	if _, ok := e.mode(); !ok {
		return model.Choice{}, cast.ErrUnsupported
	}
	ctx, cancel := e.command(ctx)
	defer cancel()
	if err := e.applyChoice(ctx, choice); err != nil {
		return model.Choice{}, err
	}
	e.notify()
	if actual, ok := e.choice(); ok {
		return actual, nil
	}
	// 新选择的加载被换歌等操作接管，还不知道实际的清晰度。
	return choice, nil
}

func (e *Engine) applyChoice(ctx context.Context, choice model.Choice) (err error) {
	e.gate.Lock()
	actual, _ := e.choice()
	restore := e.caster.SetChoice(choice)
	defer func() {
		if err != nil {
			restore()
		}
	}()
	if e.gate.Halted() && !e.starting() {
		// 停止投屏后只保存选择，重新投屏或换歌时使用；已经在重新投屏时仍要按新的选择起播。
		e.gate.Unlock()
		return nil
	}
	if song := e.gate.Song(); song != nil && !e.gate.Confirmed(song.URL) {
		// 还没有起播成功，不等原来的那一档，直接用新的选择重新起播。
		url, token, _ := e.gate.BeginRecast()
		_, err = e.runPlayback(url, token, true)
		return err
	}
	e.gate.Unlock()
	if actual == choice {
		return nil
	}
	return e.caster.ApplyChoice(ctx)
}

// choice 返回当前歌曲实际使用的清晰度和取源方式，尚未取源时 ok 为 false。
func (e *Engine) choice() (choice model.Choice, ok bool) {
	quality, hasQuality := e.caster.Quality()
	format, hasFormat := e.caster.Format()
	return model.Choice{Quality: quality, Format: format}, hasQuality && hasFormat
}

// mode 返回当前投屏方式的播放模式；小电视自行取源，ok 为 false。
func (e *Engine) mode() (mode model.Mode, ok bool) {
	switch e.caster.Kind() {
	case cast.Local:
		return model.LocalMode(), true
	case cast.DLNA:
		return e.settings.Mode(), true
	default:
		return model.Mode{}, false
	}
}

// currentQN 返回播放端当前的 qn，未知时为 0。
func (e *Engine) currentQN() uint32 {
	quality, _ := e.caster.Quality()
	return uint32(quality)
}

// MediaQualities 查询歌曲在当前播放模式下可用的清晰度和取源方式。
func (e *Engine) MediaQualities(ctx context.Context, song string) ([]model.MediaQuality, error) {
	mode, ok := e.mode()
	if !ok || e.caster.Live() {
		return []model.MediaQuality{}, nil
	}
	ctx, cancel := e.bind(ctx)
	defer cancel()
	items, err := sources.Qualities(ctx, song)
	if err != nil {
		return nil, err
	}
	// 同一首歌的可用格式随代理、HLS 开关变化，查询之后再读取设置。
	mode, _ = e.mode()
	return model.AvailableQualities(items, mode, e.currentQN())
}
