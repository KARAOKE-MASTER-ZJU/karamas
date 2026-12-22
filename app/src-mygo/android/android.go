// Package android 是 KARAM@S 在 Android 上的平台能力。Kotlin 实现在 kotlin 目录，由 mygo build 编入应用；
// 这里只做参数和结果的转换，其他平台不要调用。
package android

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/egoist/mygo"
)

var host = mygo.Native("karamas")

// call 只保留 Kotlin 给出的说明，去掉 MyGO 加在前面的错误代码。
func call(ctx context.Context, method string, args, reply any) error {
	err := host.Call(ctx, method, args, reply)
	if native, ok := errors.AsType[*mygo.NativeError](err); ok {
		return errors.New(native.Message)
	}
	return err
}

func run(ctx context.Context, method string, args any) error { return call(ctx, method, args, nil) }

func on[T any](event string, f func(T)) {
	host.On(event, func(data []byte) {
		var value T
		if json.Unmarshal(data, &value) == nil {
			f(value)
		}
	})
}

// Network 系统网络。
type Network struct {
	// Handle android_setsocknetwork 使用的句柄。
	Handle uint64 `json:"handle"`
	// Kind wifi、ethernet、cellular、vpn，系统没有给出时为空。
	Kind      string   `json:"kind"`
	Addresses []string `json:"addresses"`
}

// Networks 本机当前的全部网络。
type Networks struct {
	Networks []Network `json:"networks"`
	// Internet 双网分流接通后承载联网请求的移动数据，0 表示使用系统默认网络。
	Internet uint64 `json:"internet"`
	// Hotspots 正在共享的 Wi-Fi 热点网卡名，Android 16 起提供。
	Hotspots []string `json:"hotspots"`
}

// OnNetworks 在网络连接、断开、地址或类型变化时调用 f。
func OnNetworks(f func(Networks)) { on("networks", f) }

// OnClosed 在用户关闭应用页面、而进程仍在运行时调用 f。
func OnClosed(f func()) { on("closed", func(any) { f() }) }

// OnBack 在 InterceptBack 开启期间，用户触发系统返回时调用 f。
func OnBack(f func()) { on("back", func(any) { f() }) }

// OnPlaybackReturned 在外接屏断开、画面已自动移回应用时调用 f。
func OnPlaybackReturned(f func()) { on("playbackReturned", func(any) { f() }) }

// permissions 系统同一时间只处理一个权限申请，后来的会被直接拒绝。
var permissions sync.Mutex

// DefaultNetwork 系统默认网络。
type DefaultNetwork struct {
	Kind      string   `json:"kind"`
	Interface string   `json:"interface"`
	Addresses []string `json:"addresses"`
}

// EnsureAccess 取得访问局域网的权限，返回当前默认网络。
func EnsureAccess(ctx context.Context) (network DefaultNetwork, err error) {
	permissions.Lock()
	defer permissions.Unlock()
	err = call(ctx, "ensureAccess", nil, &network)
	return
}

// AcquireMulticast 允许接收 Wi-Fi 组播，每次调用对应一次 ReleaseMulticast。
func AcquireMulticast(ctx context.Context) error { return run(ctx, "acquireMulticast", nil) }

// ReleaseMulticast 撤销一次 AcquireMulticast。
func ReleaseMulticast(ctx context.Context) error { return run(ctx, "releaseMulticast", nil) }

// CellularInternet 双网分流状态，Active 表示移动数据已接通并承载联网请求。
type CellularInternet struct {
	Enabled bool `json:"enabled"`
	Active  bool `json:"active"`
}

// GetCellularInternet 返回双网分流状态。
func GetCellularInternet(ctx context.Context) (state CellularInternet, err error) {
	err = call(ctx, "cellularInternet", nil, &state)
	return
}

// SetCellularInternet 开关双网分流，开启时等移动数据接通或超时后返回。
func SetCellularInternet(ctx context.Context, enabled bool) (state CellularInternet, err error) {
	err = call(ctx, "setCellularInternet", map[string]bool{"enabled": enabled}, &state)
	return
}

// StartCasting 启动前台服务，锁屏后继续投屏。
func StartCasting(ctx context.Context, roomID string) error {
	permissions.Lock()
	defer permissions.Unlock()
	return run(ctx, "startCasting", map[string]string{"roomId": roomID})
}

// StopCasting 停止前台服务。
func StopCasting(ctx context.Context) error { return run(ctx, "stopCasting", nil) }

// MoveToBackground 返回桌面。
func MoveToBackground(ctx context.Context) error { return run(ctx, "moveToBackground", nil) }

// InterceptBack 开启后系统返回不再由系统处理，改为通知 OnBack。
func InterceptBack(ctx context.Context, enabled bool) error {
	return run(ctx, "interceptBack", map[string]bool{"enabled": enabled})
}

// VersionCode 返回已安装应用的 versionCode。
func VersionCode(ctx context.Context) (code int64, err error) {
	err = call(ctx, "versionCode", nil, &code)
	return
}

// InstallUpdate 校验安装包并唤起系统安装器。
func InstallUpdate(ctx context.Context, path string, versionCode int64) error {
	return run(ctx, "installUpdate", map[string]any{"path": path, "versionCode": versionCode})
}

// EnableVideoFullscreen 让播放文档里的网页视频可以全屏，在主窗口创建后调用一次。
func EnableVideoFullscreen(ctx context.Context) error {
	return run(ctx, "enableVideoFullscreen", nil)
}

// Display 外接屏。
type Display struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// Displays 枚举外接屏。
func Displays(ctx context.Context) (displays []Display, err error) {
	err = call(ctx, "displays", nil, &displays)
	return
}

// IdentifyDisplays 在每块外接屏上短暂显示编号，ids 须与当前列表一致。
func IdentifyDisplays(ctx context.Context, ids []string) error {
	return run(ctx, "identifyDisplays", map[string][]string{"ids": ids})
}

// PresentPlayback 把播放文档移到外接屏，页面不重新加载。
func PresentPlayback(ctx context.Context, output string) error {
	return run(ctx, "presentPlayback", map[string]string{"output": output})
}

// ReturnPlayback 把播放文档移回主窗口。
func ReturnPlayback(ctx context.Context) error { return run(ctx, "returnPlayback", nil) }
