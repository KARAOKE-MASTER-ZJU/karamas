// Package session 管理当前歌曲的媒体会话：取源、准备、预取和失效。
package session

import (
	"context"
	"sync"

	"karamas/core/model"
)

// Durations 按歌曲地址保存时长（秒），媒体会话写入，引擎读取。
type Durations struct {
	mu     sync.Mutex
	values map[string]int
}

func (d *Durations) Get(song string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.values[song]
}

func (d *Durations) Set(song string, seconds int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.values == nil {
		d.values = make(map[string]int)
	}
	d.values[song] = seconds
}

// PlayerType 本机播放器应使用的播放方式。
type PlayerType string

const (
	PlayerNative PlayerType = "native"
	PlayerHLS    PlayerType = "hls"
	PlayerFLV    PlayerType = "flv"
)

// Media 准备好的媒体，具体类型由本包定义。
type Media interface {
	// MIME 投屏元数据使用的类型，未知时为空。
	MIME() string
	Player() PlayerType
}

// Request 创建媒体会话的条件。
type Request struct {
	Song      string
	Preferred model.Choice
	// Allowed 当前播放端允许的取源方式，避免回退到已关闭的模式。
	Allowed []model.Format
	// HLSDirect 设备直连上游，本机只提供 HLS 清单。
	HLSDirect bool
	// Local 本机播放，媒体地址使用固定的会话路径。
	Local bool
}

// Sessions 一个媒体服务下的会话，同一时间只有一个有效。
type Sessions struct {
	Durations Durations
}

// Session 一次播放对应的媒体会话，换歌或关闭后立即失效。
type Session struct{ Request }

func New() *Sessions { panic("未移植") }

// Activate 创建新会话并取消上一个。
func (s *Sessions) Activate(r Request) *Session { panic("未移植") }

// Current 返回仍有效的当前会话，没有时为 nil。
func (s *Sessions) Current() *Session { panic("未移植") }

// Clear 取消并移除当前会话。
func (s *Sessions) Clear() { panic("未移植") }

// SetAudioDelay 设置之后创建的会话使用的声音偏移，范围为 ±5000 毫秒。
func (s *Sessions) SetAudioDelay(milliseconds int) error { panic("未移植") }

// ProxyPath 为资源路径加上本次连接的访问令牌。
func (s *Sessions) ProxyPath(resource string) string { panic("未移植") }

// Prepare 取源并准备媒体。多个请求共用同一次准备，会话失效时立即返回。
func (s *Session) Prepare(ctx context.Context) (Media, error) { panic("未移植") }

// Path 返回带会话代次的媒体路径。
func (s *Session) Path() string { panic("未移植") }

// Choice 返回实际使用的清晰度和取源方式，准备完成前为请求的偏好。
func (s *Session) Choice() model.Choice { panic("未移植") }

// Live 报告是否已识别为直播。
func (s *Session) Live() bool { panic("未移植") }

// Stopped 报告会话是否已失效。
func (s *Session) Stopped() bool { panic("未移植") }

// WarmSeek 预取目标位置附近的数据，只保留最新一次。
func (s *Session) WarmSeek(seconds int) { panic("未移植") }

// AudioDelay 返回实际生效的声音偏移；当前媒体不能调整时 ok 为 false。
func (s *Session) AudioDelay() (milliseconds int, ok bool) { panic("未移植") }
