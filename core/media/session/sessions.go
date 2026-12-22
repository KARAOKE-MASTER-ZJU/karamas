package session

import (
	"context"
	"crypto/rand"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"karamas/core/model"
)

// Durations 按歌曲地址保存时长（秒），媒体会话写入，引擎读取。
type Durations struct {
	mu     sync.Mutex
	values map[string]int
}

func (d *Durations) Get(song string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.values[song]
}

func (d *Durations) Set(song string, seconds int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.values == nil {
		d.values = make(map[string]int)
	}
	d.values[song] = seconds
}

// Request 创建媒体会话的条件。
type Request struct {
	Song      string
	Preferred model.Choice
	// Allowed 当前播放端允许的取源方式，避免回退到已关闭的模式。
	Allowed []model.Format
	// HLSDirect 设备直连上游，本机只提供 HLS 清单。
	HLSDirect bool
	// Local 本机播放，媒体地址使用固定的会话路径。
	Local bool
}

// 代次在整个进程内递增，旧服务发出的地址不会在新服务上生效。
var generations atomic.Uint64

const pathPrefix = "__ktv_media/"

// Sessions 一个媒体服务下的会话，同一时间只有一个有效。
type Sessions struct {
	Durations Durations
	// Fetch 设备有没有来取发出去的代理地址。
	Fetch FetchWatch

	token      string
	prepare    func(context.Context, *Session) (Media, error)
	mu         sync.Mutex
	current    *Session
	audioDelay int
}

func New() *Sessions {
	return &Sessions{
		token:   rand.Text(),
		prepare: func(ctx context.Context, s *Session) (Media, error) { return s.resolve(ctx) },
	}
}

// Activate 创建新会话并取消上一个。
func (s *Sessions) Activate(r Request) *Session {
	s.mu.Lock()
	session := newSession(r, s)
	previous := s.current
	s.current = session
	s.mu.Unlock()
	if previous != nil {
		previous.Cancel()
	}
	logger.Infof("切换当前曲目媒体会话: generation=%d, quality=%s", session.generation, r.Preferred.Quality.Label())
	return session
}

// Current 返回仍有效的当前会话，没有时为 nil。
func (s *Sessions) Current() *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil || s.current.Stopped() {
		return nil
	}
	return s.current
}

// Clear 取消并移除当前会话。
func (s *Sessions) Clear() {
	s.mu.Lock()
	previous := s.current
	s.current = nil
	s.mu.Unlock()
	if previous != nil {
		previous.Cancel()
	}
}

// SetAudioDelay 设置之后创建的会话使用的声音偏移，范围为 ±5000 毫秒。
func (s *Sessions) SetAudioDelay(milliseconds int) error {
	if milliseconds < -5000 || milliseconds > 5000 {
		return errors.New("声音偏移须在 -5000 到 5000 毫秒之间")
	}
	s.mu.Lock()
	s.audioDelay = milliseconds
	s.mu.Unlock()
	return nil
}

// ProxyPath 为资源路径加上本次连接的访问令牌。
func (s *Sessions) ProxyPath(resource string) string { return s.token + "/" + resource }

// Resource 校验路径开头的令牌，返回令牌之后的资源路径。
func (s *Sessions) Resource(path string) (resource string, ok bool) {
	token, resource, ok := strings.Cut(path, "/")
	return resource, ok && token == s.token
}

// Find 返回资源路径所属的会话和其中的资源名；会话已被取代或失效时返回 nil。
func (s *Sessions) Find(resource string) (session *Session, name string) {
	path, ok := strings.CutPrefix(resource, pathPrefix)
	if !ok {
		return nil, ""
	}
	i := strings.IndexAny(path, "/.")
	if i < 0 {
		return nil, ""
	}
	generation, err := strconv.ParseUint(path[:i], 10, 64)
	current := s.Current()
	if err != nil || current == nil || current.generation != generation {
		return nil, ""
	}
	return current, path[i+1:]
}
