package lan

import (
	"net/netip"
	"sync/atomic"
	"syscall"
)

// internet 承载联网请求的系统网络，0 表示由系统选择。
var internet atomic.Uint64

// SetInternet 指定联网请求使用的系统网络，传 0 恢复由系统选择。
//
// Android 的 bindProcessToNetwork 只影响经过系统 C 库的连接，Go 直接调用系统接口，要逐个绑定。
func SetInternet(handle uint64) {
	if internet.Swap(handle) == handle {
		return
	}
	route := "系统默认网络"
	if handle != 0 {
		route = "移动数据"
	}
	logger.Infof("联网请求走%s", route)
}

// InternetControl 让联网请求走 SetInternet 指定的网络，签名与 net.Dialer 的 Control 一致。
func InternetControl(_, address string, c syscall.RawConn) error {
	handle := internet.Load()
	if handle == 0 {
		return nil
	}
	target, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	if target.Addr().IsLoopback() {
		return nil
	}
	return bind(c, handle, target.Addr())
}
