//go:build android

package lan

/*
#cgo LDFLAGS: -landroid
#include <android/multinetwork.h>
*/
import "C"

// bindNetwork 让 socket 使用指定的系统网络，句柄 0 表示不指定；API 23 起提供。
func bindNetwork(fd uintptr, handle uint64) error {
	if r, err := C.android_setsocknetwork(C.net_handle_t(handle), C.int(fd)); r != 0 {
		return err
	}
	return nil
}
