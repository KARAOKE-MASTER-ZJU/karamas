// Package watch 提供可等待变化的共享值，多个等待者各自观察最新值，不积压历史。
package watch

import (
	"context"
	"sync"
)

// Value 可等待变化的值，零值可直接使用。
type Value[T any] struct {
	mu      sync.Mutex
	value   T
	changed chan struct{}
}

// New 创建带初始值的 Value。
func New[T any](value T) *Value[T] { return &Value[T]{value: value} }

// Get 读取当前值，返回的通道在下一次 Set 或 Update 时关闭。
func (v *Value[T]) Get() (T, <-chan struct{}) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.changed == nil {
		v.changed = make(chan struct{})
	}
	return v.value, v.changed
}

// Load 读取当前值。
func (v *Value[T]) Load() T {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.value
}

// Set 写入新值并通知全部等待者。
func (v *Value[T]) Set(value T) { v.Update(func(T) T { return value }) }

// Update 在锁内根据当前值计算新值，并通知全部等待者。
func (v *Value[T]) Update(f func(T) T) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.value = f(v.value)
	if v.changed != nil {
		close(v.changed)
		v.changed = nil
	}
}

// Wait 等到条件成立并返回当时的值；ctx 结束时返回其错误。
func (v *Value[T]) Wait(ctx context.Context, ok func(T) bool) (T, error) {
	for {
		value, changed := v.Get()
		if ok(value) {
			return value, nil
		}
		select {
		case <-ctx.Done():
			return value, context.Cause(ctx)
		case <-changed:
		}
	}
}
