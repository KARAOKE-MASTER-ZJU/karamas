//go:build !android && !ios

package main

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/egoist/mygo"
)

// needsLocalNetworkPermission 访问局域网前是否要申请系统权限。
const needsLocalNetworkPermission = false

func (a *App) watchPlatform() {}

func ensureNetworkAccess(context.Context) error { return nil }

// acquireMulticast 取得搜索设备所需的组播权限，返回释放函数。
func acquireMulticast(context.Context) (release func()) { return func() {} }

func startCastingService(context.Context, string) error { return nil }
func stopCastingService(context.Context) error          { return nil }

func processAge() time.Duration { return 0 }

// saveExport 让用户选择位置并保存日志，取消时返回 false。
func saveExport(parent *mygo.Window, path string) (bool, error) {
	target, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
		Parent: parent, Title: "保存日志", DefaultPath: filepath.Base(path),
		Filters: []mygo.FileFilter{{Name: "日志文件", Extensions: []string{"txt"}}},
	})
	if err != nil || target == "" {
		return false, withCode("LOG_SAVE", err)
	}
	text, err := os.ReadFile(path)
	if err == nil {
		err = os.WriteFile(target, text, 0o644)
	}
	return err == nil, withCode("LOG_SAVE", err)
}

// cellularInternet Android 双网分流状态，Active 表示移动数据已接通并承载联网请求。
type cellularInternet struct {
	Enabled bool `json:"enabled"`
	Active  bool `json:"active"`
}

// GetCellularInternet 只有 Android 支持，其他平台返回 null。
func (a *App) GetCellularInternet() *cellularInternet { return nil }

// SetCellularInternet 只有 Android 支持。
func (a *App) SetCellularInternet(enabledArgs) (*cellularInternet, error) {
	return nil, failure("UNSUPPORTED", "只有 Android 支持双网分流。")
}

// MoveToBackground 只在 Android 上返回桌面。
func (a *App) MoveToBackground() {}

// InterceptBack 只在 Android 上接管系统返回。
func (a *App) InterceptBack(enabledArgs) {}
