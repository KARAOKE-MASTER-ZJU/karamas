package session

import (
	"sync"
	"time"

	"karamas/core/log"
)

var logger = log.New("DLNA1080")

// fetchWait 播放命令送达后，等待设备来取媒体的时间。
const fetchWait = 10 * time.Second

// FetchWatch 记录设备有没有从本机取用发出去的代理地址，用来发现设备连不到本机。零值可用。
type FetchWatch struct {
	mu      sync.Mutex
	active  bool
	since   time.Time
	fetched bool
	warned  bool
}

// Begin 即将把代理地址发给设备。设备可能在设置地址后立即预取，所以在设置前调用。
func (f *FetchWatch) Begin() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.active, f.since, f.fetched, f.warned = true, time.Time{}, false, false
}

// Confirm 播放命令已送达，开始计时。加载失败时不会确认，也就不判断。
func (f *FetchWatch) Confirm() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.since = time.Now()
}

// End 发给设备的不是代理地址，不再判断。
func (f *FetchWatch) End() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.active = false
}

// Record 设备通过来源检查并带着有效令牌访问了代理。
func (f *FetchWatch) Record() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetched = true
}

// Unfetched 报告播放命令送达满等待时间后，设备仍未成功访问代理。
func (f *FetchWatch) Unfetched() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.active || f.fetched || f.since.IsZero() || time.Since(f.since) < fetchWait {
		return false
	}
	if !f.warned {
		f.warned = true
		logger.Warnf("播放命令送达 %d 秒后，设备仍未从本机拉取媒体", int(fetchWait.Seconds()))
	}
	return true
}
