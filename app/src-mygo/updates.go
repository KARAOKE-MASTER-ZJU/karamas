package main

import (
	"context"
	"errors"

	"github.com/egoist/mygo"

	"karamas/app/src-mygo/updater"
)

type downloadProgress struct {
	Downloaded int64 `json:"downloaded"`
	// Total 总大小未知时为 null。
	Total *int64 `json:"total"`
}

func updateError(err error) error {
	if errors.Is(err, updater.ErrCancelled) {
		return failure("UPDATE_CANCELLED", err.Error())
	}
	return withCode("UPDATE_ERROR", err)
}

// UpdateSupported 报告应用能否自行更新。
func (a *App) UpdateSupported() bool { return updater.Supported() }

// CheckUpdate 检查更新，没有新版本时返回 null。
func (a *App) CheckUpdate(ctx context.Context) (*updater.Info, error) {
	info, err := a.updates.Check(ctx)
	return info, updateError(err)
}

// DownloadUpdate 下载检查到的更新。页面收到第一次进度后才开放取消按钮。
func (a *App) DownloadUpdate(ctx context.Context, _ emptyArgs, onProgress *mygo.Channel[downloadProgress]) error {
	return updateError(a.updates.Download(ctx, func(downloaded, total int64) {
		progress := downloadProgress{Downloaded: downloaded}
		if total > 0 {
			progress.Total = &total
		}
		_ = onProgress.Send(progress)
	}))
}

// CancelUpdateDownload 取消正在进行的下载。
func (a *App) CancelUpdateDownload() { a.updates.Cancel() }

// InstallUpdate 结束投屏并安装已下载的更新。
func (a *App) InstallUpdate(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	// 安装完成前不能再启动投屏。
	a.casting.Lock()
	defer a.casting.Unlock()
	return updateError(a.updates.Install(ctx, func() error {
		a.engine.Stop()
		if err := stopCastingService(ctx); err != nil {
			return err
		}
		a.records.Flush()
		return nil
	}))
}
