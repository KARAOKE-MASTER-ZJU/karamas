package cache

import (
	"context"
	"maps"
)

// OpenStream 登记一个响应流，歌曲关闭或流被中断时返回的 ctx 取消。结束后须调用 done。
func (s *Song) OpenStream(ctx context.Context) (_ context.Context, done context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streams[ctx] = cancel
	return ctx, func() {
		s.mu.Lock()
		delete(s.streams, ctx)
		s.mu.Unlock()
		stop()
		cancel()
	}
}

// MarkStreams 记下当前的响应流，返回的函数只中断这些流，之后建立的不受影响。
// 定位前调用，设备确认定位后再中断；已缓存的数据保留。
func (s *Song) MarkStreams() (interrupt func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	marked := maps.Clone(s.streams)
	return func() {
		for _, cancel := range marked {
			cancel()
		}
	}
}
