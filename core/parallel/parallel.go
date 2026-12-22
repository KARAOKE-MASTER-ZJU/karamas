// Package parallel 并发执行一组任务，任一失败即取消其余并返回首个错误。
package parallel

import (
	"context"
	"sync"
)

// Do 同时执行全部任务。
func Do(ctx context.Context, tasks ...func(context.Context) error) error {
	return Each(ctx, len(tasks), len(tasks), func(ctx context.Context, i int) error { return tasks[i](ctx) })
}

// Each 按序启动 f(0) 到 f(n-1)，同时运行的数量不超过 limit。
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
