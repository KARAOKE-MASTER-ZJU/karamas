//go:build !android

package lan

// bindNetwork 只有 Android 会改变进程的默认网络，其他系统按路由表选择。
func bindNetwork(uintptr, uint64) error { return nil }
