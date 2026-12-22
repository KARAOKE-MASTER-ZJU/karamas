package cast

import "context"

// Lock 让发往设备的命令依次执行，等待期间可随 ctx 取消。
type Lock chan struct{}

func NewLock() Lock { return make(Lock, 1) }

// Lock 取得锁；ctx 先结束时返回其原因，不持有锁。
func (l Lock) Lock(ctx context.Context) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// TryLock 只在空闲时取得锁。
func (l Lock) TryLock() bool {
	select {
	case l <- struct{}{}:
		return true
	default:
		return false
	}
}

func (l Lock) Unlock() { <-l }
