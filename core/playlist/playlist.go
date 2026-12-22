// Package playlist 同步点歌房歌单，保护切歌期间的进度，并承载网页遥控的连接。
package playlist

import (
	"context"
	"sync"
	"time"
)

// Song 歌单里的一首歌。
type Song struct {
	// ID 旧版点歌台可能不提供，此时为空。
	ID string
	// URL 播放和比较用的地址；B 站视频统一为 BVxxx-page0。
	URL     string
	Title   string
	AddedBy string
}

// State 最近一次同步得到的房间状态。
type State struct {
	Queued, Sung int
	// SyncError 重试耗尽或定时同步连续失败后的说明，同步成功后清空。
	SyncError string
}

// Manager 一个房间的歌单。
type Manager struct {
	// Gate 设备当前歌曲和进度保护，与房间歌单的当前歌分开记录。
	Gate *Gate
}

// NewManager 创建歌单管理器。房间换歌时调用 onSong，调用时不持有 Gate 的锁，onSong 不得阻塞。
func NewManager(baseURL, roomID string, onSong func(url string)) *Manager { panic("未移植") }

// Run 同步歌单直到 ctx 取消。remote 为 nil 时不接入网页遥控。
func (m *Manager) Run(ctx context.Context, remote *Remote) { panic("未移植") }

// Refresh 立即同步一次，优先于后台同步；失败只返回错误，不重试。
func (m *Manager) Refresh(ctx context.Context) error { panic("未移植") }

// State 返回最近同步的房间状态。
func (m *Manager) State() State { panic("未移植") }

// SwitchSong 请求点歌台切到下一首或上一首，设备播放由后续同步处理。
func (m *Manager) SwitchSong(ctx context.Context, next bool) error { panic("未移植") }

// AdvanceLocked 歌曲播完时在后台请求切歌，调用方须持有 Gate 的锁。
// 已知待唱队首时，设备立即换到这首并返回它，由调用方起播；否则返回 nil，等房间同步。
func (m *Manager) AdvanceLocked() *Song { panic("未移植") }

// Error 带错误码的房间操作错误，错误码与页面约定一致。
type Error struct{ Code, Message string }

func (e *Error) Error() string { return e.Message }

// CurrentSong 直接从点歌台读取的当前歌曲。
type CurrentSong struct{ ID, URL, Title, RoomHash string }

// CurrentSong 读取当前歌曲，不影响后台同步。
func (m *Manager) CurrentSong(ctx context.Context) (*CurrentSong, error) { panic("未移植") }

// EditCurrentPart 把当前歌曲改到另一个分 P。
func (m *Manager) EditCurrentPart(ctx context.Context, song *CurrentSong, targetURL string) error {
	panic("未移植")
}

// Gate 记录设备正在播放（或正要播放）的歌曲，过滤切歌前后不可信的进度。
//
// 除 Lock 和 Unlock 外的方法都要求调用方持有锁；引擎需要在同一把锁内组合多个操作。
type Gate struct{ sync.Mutex }

// Revision 歌曲或播放实例变化时递增，用于丢弃变化前发出的查询。
func (g *Gate) Revision() uint64 { panic("未移植") }

// Song 返回设备当前歌曲，没有时为 nil。
func (g *Gate) Song() *Song { panic("未移植") }

// SwitchTo 设备换到指定歌曲；与当前歌不同时屏蔽旧进度。nil 表示没有歌曲。
func (g *Gate) SwitchTo(song *Song) { panic("未移植") }

// Progress 返回最近的有效进度，没有时两项均为 -1。
func (g *Gate) Progress() (current, total int) { panic("未移植") }

// Confirmed 报告设备是否已确认在播放这首歌。
func (g *Gate) Confirmed(url string) bool { panic("未移植") }

// PlayToken 返回起播 url 使用的确认标识；当前歌曲不是它时 ok 为 false。
func (g *Gate) PlayToken(url string) (token uint64, ok bool) { panic("未移植") }

// BeginRecast 开始重新投屏，没有歌曲时 ok 为 false。
func (g *Gate) BeginRecast() (url string, token uint64, ok bool) { panic("未移植") }

// PlaySucceeded 确认起播成功并重新启用自动切歌；token 已失效时返回 false。
// hardwareProgress 表示进度来自设备，起播后的短时间内仍可能读到上一首的进度。
func (g *Gate) PlaySucceeded(token uint64, hardwareProgress bool, now time.Time) bool {
	panic("未移植")
}

// PlayFailed 标记起播失败，继续屏蔽旧播放器的事件，直到恢复播放或换歌。
func (g *Gate) PlayFailed(token uint64) { panic("未移植") }

// ConfirmResume 起播失败后恢复播放成功，解除等待状态。
func (g *Gate) ConfirmResume() { panic("未移植") }

// SeekSucceeded 定位成功后立即更新显示进度。
func (g *Gate) SeekSucceeded(revision uint64, seconds int) { panic("未移植") }

// Halt 停止投屏后屏蔽进度和自动切歌，直到换歌或重新起播。
func (g *Gate) Halt() { panic("未移植") }

func (g *Gate) Halted() bool { panic("未移植") }

// Filter 过滤一次采样，不可信时返回 -1。
func (g *Gate) Filter(revision uint64, current, total int) (int, int) { panic("未移植") }

// ObserveProgress 报告进度是否首次到达自动切歌的位置。
func (g *Gate) ObserveProgress(current, total int) bool { panic("未移植") }

// ObserveFinished 报告播放端给出的结束状态是否应触发自动切歌，也适用于很短的曲目。
func (g *Gate) ObserveFinished() bool { panic("未移植") }

// RemotePhase 网页遥控的注册阶段。
type RemotePhase int

const (
	RemoteDisconnected RemotePhase = iota
	RemotePending
	RemoteDisabled
	RemoteRegistered
	RemoteFailed
)

// RemoteStatus 网页遥控的注册状态。
type RemoteStatus struct {
	Phase RemotePhase
	// SessionID 只在 RemoteRegistered 时有值。
	SessionID string
	// Message 只在 RemoteFailed 时有值。
	Message string
}

// RemoteCommand 网页遥控发来的命令。
type RemoteCommand struct {
	SessionID string         `json:"sessionId"`
	Command   string         `json:"command"`
	Payload   map[string]any `json:"payload"`
}

// Remote 网页遥控，与歌单同步共用一条 WebSocket 连接。
type Remote struct{}

// NewRemote 创建遥控入口；registration 是每次建连后发送的注册帧。
func NewRemote(registration []byte, enabled bool) *Remote { panic("未移植") }

// SetEnabled 切换遥控并等待点歌台确认；断线时只保存，建连后生效。启用失败时恢复为停用。
func (r *Remote) SetEnabled(ctx context.Context, enabled bool) error { panic("未移植") }

// Status 返回当前状态，通道在下一次变化时关闭。
func (r *Remote) Status() (RemoteStatus, <-chan struct{}) { panic("未移植") }

// Accepts 报告会话是否仍有效，用于丢弃停用或重连前的命令。
func (r *Remote) Accepts(sessionID string) bool { panic("未移植") }

// Commands 收到的遥控命令。
func (r *Remote) Commands() <-chan RemoteCommand { panic("未移植") }

// Publish 上报播放状态帧，只保留最新一帧；会话已变化时丢弃。
func (r *Remote) Publish(sessionID string, frame []byte) { panic("未移植") }
