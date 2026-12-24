// Package cast 定义投屏设备的控制契约和各投屏器共用的计时、重试规则。
package cast

import (
	"context"
	"errors"

	"karamas/core/model"
)

// Kind 播放目标类型，与当前播放状态无关。
type Kind string

const (
	DLNA     Kind = "dlna"
	Bilibili Kind = "bilibili"
	Local    Kind = "local"
)

// ErrUnsupported 当前设备不支持该操作。
var ErrUnsupported = errors.New("当前设备不支持此操作")

// Progress 播放进度，单位为秒。
type Progress struct{ Current, Total int }

// Snapshot 投屏器维护的播放状态，包含设备回传校正后的进度。
type Snapshot struct {
	Progress Progress
	// Playing 播放或暂停；缓冲和定位不改变此值。
	Playing bool
	// Ended 只有播放端能确认是否结束时才有值。
	Ended *bool
}

// Capabilities 设备支持的控制能力。
type Capabilities struct {
	AbsoluteVolume bool
	Seek           bool
}

// Caster 投屏设备的控制接口。可选能力嵌入 Unsupported 取得默认实现。
//
// 所有带 ctx 的方法在 ctx 取消后都应尽快返回，且不再向设备发送后续命令。
type Caster interface {
	Kind() Kind
	Capabilities() Capabilities
	// Close 停止设备状态订阅并关闭接收连接，不向设备发送停止播放命令。
	Close()

	PlaySong(ctx context.Context, song string) error
	Resume(ctx context.Context) error
	Pause(ctx context.Context) error
	Stop(ctx context.Context) error
	Seek(ctx context.Context, seconds int) error

	// Refresh 在独立任务中查询设备并校正状态，耗时请求不阻塞进度采样。
	Refresh(ctx context.Context)
	// Snapshot 返回本地维护的播放快照。
	Snapshot() (Snapshot, bool)
	// FreezeProgress 发起自动切歌时冻结本地估算进度，播放和状态回传继续处理。
	FreezeProgress()
	// CanAutoAdvance 报告当前进度能否触发自动切歌；用户拖动进度等交互期间返回 false。
	CanAutoAdvance() bool

	// Live 报告当前媒体是否为直播。
	Live() bool
	// MediaUnfetched 报告经反向代理投出后设备迟迟没有取媒体，多半是连不到本机。
	MediaUnfetched() bool

	SetVolume(ctx context.Context, volume int) error
	// Volume 查询设备音量；设备没有给出有效音量时 ok 为 false。
	Volume(ctx context.Context) (volume int, ok bool, err error)
	// ChangeVolume 相对调节音量，只用于不支持绝对音量的设备。
	ChangeVolume(ctx context.Context, delta int) error

	// AudioDelay 返回当前媒体的声音偏移毫秒数；当前媒体不支持时 ok 为 false。
	AudioDelay() (milliseconds int, ok bool)
	SetAudioDelay(ctx context.Context, milliseconds int) error

	SetDanmaku(ctx context.Context, on bool) error
	Danmaku() (on, ok bool)

	// SetQuality 小电视按协议切换 qn；DLNA 和本机播放使用 SetChoice。
	SetQuality(ctx context.Context, quality model.Quality) error
	// SetChoice 只保存清晰度和取源方式，供之后加载媒体时使用，加载完成前 Quality 和 Format 返回这次选择。
	// 加载失败时调用 restore 恢复原来的选择。
	SetChoice(choice model.Choice) (restore func())
	// ApplyChoice 从当前位置重新加载正在播放的歌曲，使保存的选择生效。
	ApplyChoice(ctx context.Context) error
	Quality() (model.Quality, bool)
	// Format 返回当前歌曲实际使用的取源方式。
	Format() (model.Format, bool)
}

// Unsupported 为可选能力提供“不支持”的默认实现。
type Unsupported struct{}

func (Unsupported) Close()                                          {}
func (Unsupported) Refresh(context.Context)                         {}
func (Unsupported) Snapshot() (Snapshot, bool)                      { return Snapshot{}, false }
func (Unsupported) FreezeProgress()                                 {}
func (Unsupported) CanAutoAdvance() bool                            { return true }
func (Unsupported) Live() bool                                      { return false }
func (Unsupported) MediaUnfetched() bool                            { return false }
func (Unsupported) ChangeVolume(context.Context, int) error         { return ErrUnsupported }
func (Unsupported) AudioDelay() (int, bool)                         { return 0, false }
func (Unsupported) SetAudioDelay(context.Context, int) error        { return ErrUnsupported }
func (Unsupported) SetDanmaku(context.Context, bool) error          { return ErrUnsupported }
func (Unsupported) Danmaku() (on, ok bool)                          { return false, false }
func (Unsupported) SetQuality(context.Context, model.Quality) error { return ErrUnsupported }
func (Unsupported) SetChoice(model.Choice) (restore func())         { return func() {} }
func (Unsupported) ApplyChoice(context.Context) error               { return ErrUnsupported }
func (Unsupported) Quality() (model.Quality, bool)                  { return 0, false }
func (Unsupported) Format() (model.Format, bool)                    { return "", false }
