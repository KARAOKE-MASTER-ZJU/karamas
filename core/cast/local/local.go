// Package local 把播放命令交给本机播放器，媒体由回环 HTTP 服务提供。
package local

import (
	"karamas/core/cast"
	"karamas/core/media/server"
	"karamas/core/media/session"
	"karamas/core/model"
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

// Caster 本机播放投屏器。
type Caster struct {
	cast.Unsupported
}

// NewCaster 创建本机播放投屏器，send 把命令交给宿主的播放器；srv 由引擎关闭。
func NewCaster(srv *server.Server, preferred model.Choice, send func(Command) error) *Caster {
	panic("未移植")
}

// Report 接收播放器状态；不属于当前会话或已过期时返回 false。
func (c *Caster) Report(r Report) (bool, error) { panic("未移植") }
