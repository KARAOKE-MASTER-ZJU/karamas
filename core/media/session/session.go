// Package session 管理当前歌曲的媒体会话：取源、准备、预取和失效。
package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"karamas/core/media/virtualfile"
	"karamas/core/model"
	"karamas/core/sources"
)

// ErrStopped 歌曲已切换或投屏已结束，会话随之失效。
var ErrStopped = errors.New("媒体会话已失效")

// Session 一次播放对应的媒体会话，换歌或关闭后立即失效。
type Session struct {
	Request
	generation uint64
	audioDelay int
	durations  *Durations
	resolver   func(context.Context, *Session) (Media, error)
	// ctx 在会话失效时取消。
	ctx    context.Context
	cancel context.CancelCauseFunc

	mu        sync.Mutex
	preparing *preparation
	media     Media
	choice    *model.Choice
	// live 歌曲地址是不是直播网页，nil 表示尚未识别。
	live     *bool
	stopWarm context.CancelFunc
}

type preparation struct {
	done  chan struct{}
	media Media
	err   error
}

// newSession 创建会话，调用时持有 owner.mu。
func newSession(r Request, owner *Sessions) *Session {
	r.Allowed = slices.Clone(r.Allowed)
	s := &Session{Request: r, generation: generations.Add(1), audioDelay: owner.audioDelay, durations: &owner.Durations, resolver: owner.prepare}
	s.ctx, s.cancel = context.WithCancelCause(context.Background())
	return s
}

// Generation 返回会话代次，代次不同的媒体地址互不通用。
func (s *Session) Generation() uint64 { return s.generation }

// Cancel 使会话失效，停止媒体准备、预取和正在进行的响应。
func (s *Session) Cancel() {
	s.cancel(ErrStopped)
	s.mu.Lock()
	defer s.mu.Unlock()
	closeMedia(s.media)
}

func closeMedia(m Media) {
	if f, ok := m.(*file); ok {
		f.song.Close()
	} else if c, ok := m.(io.Closer); ok {
		c.Close()
	}
}

// Stopped 报告会话是否已失效。
func (s *Session) Stopped() bool { return s.ctx.Err() != nil }

// Bind 返回在 ctx 结束或会话失效时取消的 ctx。
func (s *Session) Bind(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(s.ctx, func() { cancel(ErrStopped) })
	return ctx, func() { stop(); cancel(nil) }
}

// Prepare 取源并准备媒体。多个请求共用同一次准备，会话失效时立即返回 ErrStopped。
//
// 准备只随会话取消：设备常在起播前先探测再断开，不能因此丢掉已完成的部分。失败后下一个请求会重新准备。
func (s *Session) Prepare(ctx context.Context) (Media, error) {
	s.mu.Lock()
	if s.Stopped() {
		s.mu.Unlock()
		return nil, ErrStopped
	}
	p := s.preparing
	if p == nil {
		p = &preparation{done: make(chan struct{})}
		s.preparing = p
		go s.run(p)
	}
	s.mu.Unlock()
	select {
	case <-s.ctx.Done():
		return nil, ErrStopped
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	case <-p.done:
		return p.media, p.err
	}
}

func (s *Session) run(p *preparation) {
	started := time.Now()
	p.media, p.err = s.resolver(s.ctx, s)
	s.mu.Lock()
	if s.Stopped() {
		closeMedia(p.media)
		p.media, p.err = nil, ErrStopped
	}
	if p.err != nil {
		s.preparing = nil
	} else {
		s.media = p.media
	}
	s.mu.Unlock()
	close(p.done)
	if p.err == nil {
		logger.Infof("当前曲目媒体就绪: generation=%d, quality=%s, preparation_ms=%d", s.generation, s.Preferred.Quality.Label(), time.Since(started).Milliseconds())
	}
}

func (s *Session) prepared() Media {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.media
}

// DetectLive 识别歌曲是否为直播网页，识别成功后不再重复请求。
func (s *Session) DetectLive(ctx context.Context) (bool, error) {
	s.mu.Lock()
	known := s.live
	s.mu.Unlock()
	if known != nil {
		return *known, nil
	}
	ctx, cancel := s.Bind(ctx)
	defer cancel()
	source, err := sources.ResolveLive(ctx, s.Song)
	if err != nil {
		if s.Stopped() {
			return false, ErrStopped
		}
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.live = new(source != nil)
	return *s.live, nil
}

// Live 报告是否已识别为直播。
func (s *Session) Live() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.live != nil && *s.live || isLive(s.media)
}

// Choice 返回实际使用的清晰度和取源方式，准备完成前为请求的偏好。
func (s *Session) Choice() model.Choice {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.choice != nil {
		return *s.choice
	}
	return s.Preferred
}

func (s *Session) setChoice(quality model.Quality, format model.Format) {
	s.mu.Lock()
	s.choice = &model.Choice{Quality: quality, Format: format}
	s.mu.Unlock()
}

func (s *Session) allows(f model.Format) bool { return slices.Contains(s.Allowed, f) }

// Path 返回带会话代次的媒体路径。部分设备按扩展名判断格式，须与实际内容一致。
func (s *Session) Path() string {
	name := ".mp4"
	switch format := s.Choice().Format; {
	case format == model.TS:
		name = ".ts"
	case format == model.HLS:
		name = "/master.m3u8"
	case s.Local:
		name = "/source"
	}
	return fmt.Sprintf("%s%d%s", pathPrefix, s.generation, name)
}

// WarmSeek 在设备处理定位命令期间预取目标位置附近的数据，只保留最新一次，不预先下载整首歌。
func (s *Session) WarmSeek(seconds int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopWarm != nil {
		s.stopWarm()
		s.stopWarm = nil
	}
	f, ok := s.media.(*file)
	if !ok || s.Stopped() {
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.stopWarm = cancel
	go func() {
		defer cancel()
		started := time.Now()
		// 读一遍即可让缓存块就位，内容丢弃。
		window := f.WarmupRange(seconds)
		if err := f.readAt(ctx, make([]byte, window.Len()), window.Start); err == nil {
			logger.Debugf("定位窗口预取完成: target=%ds, elapsed_ms=%d", seconds, time.Since(started).Milliseconds())
		} else if ctx.Err() == nil {
			logger.Debugf("定位预取未完成: target=%ds, error=%v", seconds, err)
		}
	}()
}

// MarkStreams 记下当前的响应，返回的函数只中断这些响应。
// 定位前调用，设备确认定位后再中断：动作快的设备此时可能已经按新位置发起请求。
func (s *Session) MarkStreams() (interrupt func()) {
	if f, ok := s.prepared().(*file); ok {
		return f.song.MarkStreams()
	}
	return func() {}
}

// AudioDelay 返回实际生效的声音偏移；当前媒体不能调整时 ok 为 false。
func (s *Session) AudioDelay() (milliseconds int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	adjustable := false
	switch m := s.media.(type) {
	case *direct:
		adjustable = m.adjustable
	case *file:
		adjustable = m.MIME() != virtualfile.MIMETS || m.delay != nil
	case *tracks:
		adjustable = true
	case *stream:
		adjustable = m.adjustable || m.delay != nil
	}
	// 设备直连上游时，本机改不了媒体内容。
	if !adjustable || s.HLSDirect && !isLive(s.media) {
		return 0, false
	}
	return s.audioDelay, true
}
