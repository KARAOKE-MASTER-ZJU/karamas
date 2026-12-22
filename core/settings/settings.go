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
	onChange   func()
}

// NewDLNA 创建默认选项：经本机代理，不启用 HLS，只接受当前设备取流。
func NewDLNA() *DLNA {
	return &DLNA{deviceOnly: true}
}

// OnChange 登记可用格式变化时的通知，供遥控立即上报。
func (d *DLNA) OnChange(f func()) {
	d.mu.Lock()
	d.onChange = f
	d.mu.Unlock()
}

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
