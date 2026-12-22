package main

import (
	"context"

	"karamas/core/bilibili"
	"karamas/core/cast/local"
	"karamas/core/engine"
	"karamas/core/model"
)

type capabilities struct {
	AbsoluteVolume bool `json:"absoluteVolume"`
	Seek           bool `json:"seek"`
	// HardwareProgress 是否从设备查询真实进度，否则由核心本地计时。
	HardwareProgress bool `json:"hardwareProgress"`
}

// playbackState 当前播放状态；未取得有效值的字段为 null。
type playbackState struct {
	SongID            *string        `json:"songId"`
	SongURL           *string        `json:"songUrl"`
	Title             *string        `json:"title"`
	AddedBy           *string        `json:"addedBy"`
	PlaylistSyncError *string        `json:"playlistSyncError"`
	CurrentSecs       *int           `json:"currentSecs"`
	TotalSecs         *int           `json:"totalSecs"`
	IsPlaying         bool           `json:"isPlaying"`
	CastStopped       bool           `json:"castStopped"`
	Volume            *int           `json:"volume"`
	IsLive            bool           `json:"isLive"`
	QueuedCount       int            `json:"queuedCount"`
	SungCount         int            `json:"sungCount"`
	QualityQN         *model.Quality `json:"qualityQn"`
	QualityFormat     *model.Format  `json:"qualityFormat"`
	Danmaku           *bool          `json:"danmaku"`
	AudioDelayMS      *int           `json:"audioDelayMs"`
	MediaUnfetched    bool           `json:"mediaUnfetched"`
	Capabilities      capabilities   `json:"capabilities"`
}

func nonEmpty(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func known(value int) *int {
	if value < 0 {
		return nil
	}
	return &value
}

func newPlaybackState(s engine.State) *playbackState {
	state := &playbackState{
		PlaylistSyncError: nonEmpty(s.Room.SyncError),
		CurrentSecs:       known(s.Current),
		TotalSecs:         known(s.Total),
		IsPlaying:         s.Playing,
		CastStopped:       s.CastStopped,
		Volume:            known(s.Volume),
		IsLive:            s.Live,
		QueuedCount:       s.Room.Queued,
		SungCount:         s.Room.Sung,
		QualityQN:         s.Quality,
		QualityFormat:     s.Format,
		Danmaku:           s.Danmaku,
		AudioDelayMS:      s.AudioDelay,
		MediaUnfetched:    s.MediaUnfetched,
		Capabilities:      capabilities(s.Capabilities),
	}
	if s.Song != nil {
		state.SongID = nonEmpty(s.Song.ID)
		state.SongURL = &s.Song.URL
		state.Title = nonEmpty(s.Song.Title)
		state.AddedBy = nonEmpty(s.Song.AddedBy)
	}
	return state
}

// PollPlayback 读取最近的播放状态，未连接时返回 null。
func (a *App) PollPlayback() *playbackState {
	e, err := a.engine.Current()
	if err != nil {
		return nil
	}
	return newPlaybackState(e.State())
}

// RefreshPlaylist 立即同步房间歌单。
func (a *App) RefreshPlaylist(ctx context.Context) error {
	e, err := a.engine.Current()
	if err != nil {
		return err
	}
	return e.RefreshPlaylist(ctx)
}

// ReportLocalPlayback 接收本机播放器的操作确认与真实进度，旧会话的消息由核心丢弃。
func (a *App) ReportLocalPlayback(ctx context.Context, args struct {
	Report local.Report `json:"report"`
}) (bool, error) {
	e, err := a.engine.Current()
	if err != nil {
		return false, err
	}
	return e.ReportLocal(ctx, args.Report)
}

// Play 恢复播放，成功后返回 true。
func (a *App) Play(ctx context.Context) (bool, error) { return a.setPlaying(ctx, true) }

// Pause 暂停播放，成功后返回 false。
func (a *App) Pause(ctx context.Context) (bool, error) { return a.setPlaying(ctx, false) }

func (a *App) setPlaying(ctx context.Context, playing bool) (bool, error) {
	e, err := a.engine.Current()
	if err != nil {
		return false, err
	}
	return e.SetPlaying(ctx, playing)
}

// TogglePause 切换播放状态，返回是否正在播放。
func (a *App) TogglePause(ctx context.Context) (bool, error) {
	e, err := a.engine.Current()
	if err != nil {
		return false, err
	}
	return e.TogglePause(ctx)
}

// NextSong 等待点歌台确认切换下一首。
func (a *App) NextSong(ctx context.Context) error { return a.switchSong(ctx, true) }

// PreviousSong 等待点歌台确认切换上一首。
func (a *App) PreviousSong(ctx context.Context) error { return a.switchSong(ctx, false) }

func (a *App) switchSong(ctx context.Context, next bool) error {
	e, err := a.engine.Current()
	if err != nil {
		return err
	}
	return e.SwitchSong(ctx, next)
}

// RecastCurrentSong 重新投屏当前曲目，并等待结果。
func (a *App) RecastCurrentSong() (engine.Outcome, error) {
	e, err := a.engine.Current()
	if err != nil {
		return "", err
	}
	outcome, err := e.Recast()
	return outcome, withCode("PLAYBACK_FAILED", err)
}

// StopCasting 停止向设备投屏并保持连接。
func (a *App) StopCasting(ctx context.Context) error {
	e, err := a.engine.Current()
	if err != nil {
		return err
	}
	return e.StopCasting(ctx)
}

// Seek 跳转到指定秒数。
func (a *App) Seek(ctx context.Context, args struct {
	Seconds uint32 `json:"seconds"`
}) error {
	e, err := a.engine.Current()
	if err != nil {
		return err
	}
	return e.Seek(ctx, int(args.Seconds))
}

// GetVolume 读取当前音量，设备没有给出时为 0。
func (a *App) GetVolume() (int, error) {
	e, err := a.engine.Current()
	if err != nil {
		return 0, err
	}
	volume, _ := e.Volume()
	return volume, nil
}

// SetVolume 设置绝对音量，返回设置后的值。
func (a *App) SetVolume(ctx context.Context, args struct {
	Volume uint32 `json:"volume"`
}) (int, error) {
	e, err := a.engine.Current()
	if err != nil {
		return 0, err
	}
	return e.SetVolume(ctx, int(args.Volume))
}

// ChangeVolume 调高或调低音量。
func (a *App) ChangeVolume(ctx context.Context, args struct {
	Step     uint32 `json:"step"`
	Increase bool   `json:"increase"`
}) error {
	if args.Step > 100 {
		return failure("INVALID_ARGUMENT", "音量步长必须在 0 到 100 之间")
	}
	e, err := a.engine.Current()
	if err != nil {
		return err
	}
	delta := int(args.Step)
	if !args.Increase {
		delta = -delta
	}
	return e.ChangeVolume(ctx, delta)
}

// SetAudioDelay 设置声音偏移，返回生效值。
func (a *App) SetAudioDelay(ctx context.Context, args struct {
	Milliseconds int32 `json:"milliseconds"`
}) (int, error) {
	e, err := a.engine.Current()
	if err != nil {
		return 0, err
	}
	return e.SetAudioDelay(ctx, int(args.Milliseconds))
}

// SetDanmaku 设置设备弹幕状态。
func (a *App) SetDanmaku(ctx context.Context, args enabledArgs) (bool, error) {
	e, err := a.engine.Current()
	if err != nil {
		return false, err
	}
	return e.SetDanmaku(ctx, args.Enabled)
}

// SetQuality 切换清晰度；小电视不带取源方式。
func (a *App) SetQuality(ctx context.Context, args quality) (quality, error) {
	level, err := args.parse()
	if err != nil {
		return quality{}, err
	}
	e, err := a.engine.Current()
	if err != nil {
		return quality{}, err
	}
	if args.Format == nil {
		return quality{QN: uint32(level)}, e.SetQuality(ctx, level)
	}
	choice, err := e.SetChoice(ctx, model.Choice{Quality: level, Format: *args.Format})
	return quality{uint32(choice.Quality), &choice.Format}, err
}

type songArgs struct {
	SongURL string `json:"songUrl"`
}

// GetBilibiliQualities 查询小电视投屏可选的清晰度。
func (a *App) GetBilibiliQualities(ctx context.Context, args songArgs) ([]bilibili.Quality, error) {
	qualities, err := bilibili.Qualities(ctx, args.SongURL)
	return qualities, withCode("UPSTREAM_ERROR", err)
}

// GetMediaQualities 查询当前播放模式下可用的清晰度和取源方式。
func (a *App) GetMediaQualities(ctx context.Context, args songArgs) ([]model.MediaQuality, error) {
	e, err := a.engine.Current()
	if err != nil {
		return nil, err
	}
	qualities, err := e.MediaQualities(ctx, args.SongURL)
	return qualities, withCode("UPSTREAM_ERROR", err)
}

// GetBilibiliCover 查询 B 站视频的默认封面。
func (a *App) GetBilibiliCover(ctx context.Context, args songArgs) (string, error) {
	cover, err := bilibili.Cover(ctx, args.SongURL)
	return cover, withCode("UPSTREAM_ERROR", err)
}

// GetCurrentBilibiliParts 查询当前歌曲可选的分 P。
func (a *App) GetCurrentBilibiliParts(ctx context.Context) (*engine.CurrentParts, error) {
	e, err := a.engine.Current()
	if err != nil {
		return nil, failure("NOT_CONNECTED", "尚未连接房间")
	}
	return e.CurrentParts(ctx)
}

// SelectCurrentBilibiliPart 提交分 P 修改，返回是否已提交。
func (a *App) SelectCurrentBilibiliPart(ctx context.Context, args struct {
	SongID    string `json:"songId"`
	PageIndex int    `json:"pageIndex"`
}) (bool, error) {
	e, err := a.engine.Current()
	if err != nil {
		return false, failure("NOT_CONNECTED", "尚未连接房间")
	}
	return e.SelectPart(ctx, args.SongID, args.PageIndex)
}
