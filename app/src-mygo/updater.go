package main

import (
	"context"
	"sync"

	"github.com/egoist/mygo"
)

// updateInfo 可安装的新版本。
type updateInfo struct {
	Version string `json:"version"`
	Notes   string `json:"notes"`
}

type downloadProgress struct {
	Downloaded int64 `json:"downloaded"`
	// Total 总大小未知时为 null。
	Total *int64 `json:"total"`
}

// updates 保存检查到的更新，下载和安装由各平台实现。
type updates struct {
	// operation 保证同一时间只有一个更新操作。
	operation sync.Mutex
	pending   *pendingUpdate

	cancelMu sync.Mutex
	cancel   context.CancelFunc
}

func updateError(err error) error { return withCode("UPDATE_ERROR", err) }

var errUpdateBusy = failure("UPDATE_ERROR", "更新操作正在进行中")

// UpdateSupported 报告应用能否自行更新。
func (a *App) UpdateSupported() bool { return canUpdate() }

// CheckUpdate 检查更新，没有新版本时返回 null。
func (a *App) CheckUpdate(ctx context.Context) (*updateInfo, error) {
	u := &a.updates
	if !u.operation.TryLock() {
		return nil, errUpdateBusy
	}
	defer u.operation.Unlock()
	info, pending, err := findUpdate(ctx)
	if err != nil {
		logger.Warnf("检查更新失败：%v", err)
		return nil, updateError(err)
	}
	u.pending = pending
	return info, nil
}

// DownloadUpdate 下载检查到的更新。
func (a *App) DownloadUpdate(ctx context.Context, _ emptyArgs, onProgress *mygo.Channel[downloadProgress]) error {
	u := &a.updates
	if !u.operation.TryLock() {
		return errUpdateBusy
	}
	defer u.operation.Unlock()
	if u.pending == nil {
		return failure("UPDATE_ERROR", "请先检查更新")
	}
	// 页面关闭后继续下载，只由 CancelUpdateDownload 取消。
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	u.setCancel(cancel)
	defer u.setCancel(nil)
	// 通知页面下载已启动，此后才开放取消按钮。
	_ = onProgress.Send(downloadProgress{})
	err := u.pending.download(ctx, a.directories.cache, func(downloaded, total int64) {
		progress := downloadProgress{Downloaded: downloaded}
		if total > 0 {
			progress.Total = &total
		}
		_ = onProgress.Send(progress)
	})
	if err != nil && ctx.Err() != nil {
		return failure("UPDATE_CANCELLED", "已取消下载")
	}
	return updateError(err)
}

func (u *updates) setCancel(cancel context.CancelFunc) {
	u.cancelMu.Lock()
	u.cancel = cancel
	u.cancelMu.Unlock()
}

// CancelUpdateDownload 取消正在进行的下载。
func (a *App) CancelUpdateDownload() {
	a.updates.cancelMu.Lock()
	defer a.updates.cancelMu.Unlock()
	if a.updates.cancel != nil {
		a.updates.cancel()
	}
}

// InstallUpdate 结束投屏并安装已下载的更新。
func (a *App) InstallUpdate(ctx context.Context) error {
	u := &a.updates
	if !u.operation.TryLock() {
		return errUpdateBusy
	}
	defer u.operation.Unlock()
	if u.pending == nil || !u.pending.downloaded {
		return failure("UPDATE_ERROR", "请先下载更新")
	}
	a.casting.Lock()
	defer a.casting.Unlock()
	ctx = context.WithoutCancel(ctx)
	// 安装即将退出应用，先停止后台任务。
	a.engine.Stop()
	if err := stopCastingService(ctx); err != nil {
		return err
	}
	a.records.Flush()
	return updateError(u.pending.install(ctx))
}
