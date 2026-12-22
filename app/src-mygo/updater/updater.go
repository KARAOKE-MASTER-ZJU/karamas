// Package updater 检查、下载和安装应用更新，下载和安装由各平台实现。
package updater

import (
	"context"
	"errors"
	"sync"

	"karamas/core/log"
)

var logger = log.New("APP")

var (
	// ErrCancelled 下载被 Cancel 取消。
	ErrCancelled = errors.New("已取消下载")

	errBusy = errors.New("更新操作正在进行中")
)

// Info 可安装的新版本。
type Info struct {
	Version string `json:"version"`
	Notes   string `json:"notes"`
}

// Updater 保存检查到的更新。同一时间只能有一个更新操作，其余的直接返回错误。
type Updater struct {
	cache string

	operation sync.Mutex
	pending   *pendingUpdate

	cancelMu sync.Mutex
	cancel   context.CancelFunc
}

// New 使用应用缓存目录 cache 存放下载的安装包。
func New(cache string) *Updater { return &Updater{cache: cache} }

// Check 检查更新，没有新版本时返回 nil。
func (u *Updater) Check(ctx context.Context) (*Info, error) {
	if !u.operation.TryLock() {
		return nil, errBusy
	}
	defer u.operation.Unlock()
	info, pending, err := findUpdate(ctx)
	if err != nil {
		logger.Warnf("检查更新失败：%v", err)
		return nil, err
	}
	u.pending = pending
	return info, nil
}

// Download 下载检查到的更新，发起的页面关闭后仍继续，只由 Cancel 取消。
// progress 在可以取消时先收到一次零进度；总大小未知时 total 为 0。
func (u *Updater) Download(ctx context.Context, progress func(downloaded, total int64)) error {
	if !u.operation.TryLock() {
		return errBusy
	}
	defer u.operation.Unlock()
	if u.pending == nil {
		return errors.New("请先检查更新")
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	u.setCancel(cancel)
	defer u.setCancel(nil)
	progress(0, 0)
	err := u.pending.download(ctx, u.cache, progress)
	if err != nil && ctx.Err() != nil {
		return ErrCancelled
	}
	return err
}

func (u *Updater) setCancel(cancel context.CancelFunc) {
	u.cancelMu.Lock()
	u.cancel = cancel
	u.cancelMu.Unlock()
}

// Cancel 取消正在进行的下载。
func (u *Updater) Cancel() {
	u.cancelMu.Lock()
	defer u.cancelMu.Unlock()
	if u.cancel != nil {
		u.cancel()
	}
}

// Install 安装已下载的更新。安装会退出应用，确认可以安装后先调用 stop 停止后台任务。
func (u *Updater) Install(ctx context.Context, stop func() error) error {
	if !u.operation.TryLock() {
		return errBusy
	}
	defer u.operation.Unlock()
	if u.pending == nil || !u.pending.downloaded {
		return errors.New("请先下载更新")
	}
	if err := stop(); err != nil {
		return err
	}
	return u.pending.install(ctx)
}
