package cache

import (
	"context"
	"sync"
)

// streams 登记正在进行的响应流，定位后用来中断旧的响应。
type streams struct {
	mu     sync.Mutex
	next   uint64
	active map[uint64]context.CancelFunc
}

// OpenStream 登记一个响应流，歌曲关闭或流被中断时返回的 ctx 取消。结束后须调用 done。
func (s *Song) OpenStream(ctx context.Context) (_ context.Context, done context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	s.streams.mu.Lock()
	defer s.streams.mu.Unlock()
	if s.streams.active == nil {
		s.streams.active = make(map[uint64]context.CancelFunc)
	}
	id := s.streams.next
	s.streams.next++
	s.streams.active[id] = cancel
	return ctx, func() {
		s.streams.mu.Lock()
		delete(s.streams.active, id)
		s.streams.mu.Unlock()
		stop()
		cancel()
	}
}

// MarkStreams 记下当前的响应流，返回的函数只中断这些流，之后建立的不受影响。
// 定位前调用，设备确认定位后再中断；已缓存的数据保留。
func (s *Song) MarkStreams() (interrupt func()) {
	s.streams.mu.Lock()
	cutoff := s.streams.next
	s.streams.mu.Unlock()
	return func() {
		s.streams.mu.Lock()
		defer s.streams.mu.Unlock()
		for id, cancel := range s.streams.active {
			if id < cutoff {
				cancel()
			}
		}
	}
}
