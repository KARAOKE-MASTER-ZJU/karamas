// Package parallel 提供可取消的并发执行和互斥。
package parallel

import (
	"context"
	"sync"
)

// Do 同时执行全部任务，任一失败即取消其余并返回首个错误。
func Do(ctx context.Context, tasks ...func(context.Context) error) error {
	return Each(ctx, len(tasks), len(tasks), func(ctx context.Context, i int) error { return tasks[i](ctx) })
}

// Each 按序启动 f(0) 到 f(n-1)，同时运行的数量不超过 limit，出错时与 Do 相同。
func Each(ctx context.Context, limit, n int, f func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	slots := make(chan struct{}, max(limit, 1))
	var wg sync.WaitGroup
	for i := range n {
		slots <- struct{}{}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			if err := f(ctx, i); err != nil {
				cancel(err)
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

// Lock 等待时可以取消的互斥锁，用于持有期间需要访问网络的场合。
type Lock chan struct{}

func NewLock() Lock { return make(Lock, 1) }

// Lock 取得锁；ctx 先取消时返回取消原因，不持有锁。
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
