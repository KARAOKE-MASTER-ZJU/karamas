// Package settings 保存 DLNA 投屏在运行期间可修改的选项。
package settings

import (
	"sync"

	"karamas/core/model"
)

// DLNA 设备投屏选项，由引擎持有并交给投屏器、媒体服务和诊断共用。
type DLNA struct {
	mu         sync.Mutex
	direct     bool
	hls        bool
	deviceOnly bool
	preferred  model.Choice
	actual     *model.Choice
	onChange   func()
}

var defaultChoice = model.Choice{Quality: model.P720, Format: model.MP4}

// NewDLNA 创建默认选项：经本机代理，不启用 HLS，只接受当前设备取流。
func NewDLNA() *DLNA {
	return &DLNA{deviceOnly: true, preferred: defaultChoice}
}

// OnChange 登记可用格式或播放状态变化时的通知，供遥控立即上报。
func (d *DLNA) OnChange(f func()) {
	d.mu.Lock()
	d.onChange = f
	d.mu.Unlock()
}

// Notify 发出一次通知，供投屏器在播放状态变化时使用。
func (d *DLNA) Notify() { d.set(func() {}) }

func (d *DLNA) set(apply func()) {
	d.mu.Lock()
	apply()
	notify := d.onChange
	d.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// SetDirect 切换设备直连；只影响可用格式，不覆盖保存的清晰度偏好。
func (d *DLNA) SetDirect(enabled bool) { d.set(func() { d.direct = enabled }) }

// SetHLS 切换 HLS 播放；媒体由本机代理还是设备直连取决于反向代理开关。
func (d *DLNA) SetHLS(enabled bool) { d.set(func() { d.hls = enabled }) }

// SetDeviceOnly 限制媒体代理只接受当前设备的请求，对后续请求立即生效。
func (d *DLNA) SetDeviceOnly(enabled bool) {
	d.mu.Lock()
	d.deviceOnly = enabled
	d.mu.Unlock()
}

func (d *DLNA) Direct() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.direct
}

func (d *DLNA) DeviceOnly() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.deviceOnly
}

// Mode 返回当前开关对应的播放模式。
func (d *DLNA) Mode() model.Mode {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.direct {
		return model.DirectMode(d.hls)
	}
	return model.ProxyMode(d.hls)
}

// Reset 开始新会话时写入初始偏好，并清除上一会话实际使用的档位。
func (d *DLNA) Reset(preferred model.Choice) {
	d.mu.Lock()
	d.preferred, d.actual = preferred, nil
	d.mu.Unlock()
}

// Preferred 返回用户保存的清晰度和取源方式。
func (d *DLNA) Preferred() model.Choice {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.preferred
}

func (d *DLNA) SetPreferred(c model.Choice) {
	d.mu.Lock()
	d.preferred = c
	d.mu.Unlock()
}

// Actual 返回当前歌曲实际使用的组合；尚未取源时 ok 为 false。
func (d *DLNA) Actual() (choice model.Choice, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.actual == nil {
		return model.Choice{}, false
	}
	return *d.actual, true
}

func (d *DLNA) SetActual(c model.Choice) {
	d.mu.Lock()
	d.actual = &c
	d.mu.Unlock()
}

func (d *DLNA) ClearActual() {
	d.mu.Lock()
	d.actual = nil
	d.mu.Unlock()
}

// Quality 返回界面应显示的清晰度：已取源时为实际档位，否则为偏好。
func (d *DLNA) Quality() model.Quality {
	if c, ok := d.Actual(); ok {
		return c.Quality
	}
	return d.Preferred().Quality
}
