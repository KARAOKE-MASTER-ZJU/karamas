package bilibili

import (
	"sync/atomic"
	"time"
)

// Session 登录会话，持久化由宿主负责。
type Session struct {
	AccessToken string `json:"access_token"`
	MID         uint64 `json:"mid"`
	// ExpiresAt 过期时间（Unix 秒），未知时为 nil。
	ExpiresAt *int64 `json:"expires_at"`
}

var current atomic.Pointer[Session]

// SetSession 更新取源使用的登录会话，退出登录时传 nil。
func SetSession(s *Session) {
	if s != nil {
		s = new(*s)
	}
	current.Store(s)
}

// CurrentSession 返回当前登录会话，未登录时为 nil。
func CurrentSession() *Session {
	if s := current.Load(); s != nil {
		return new(*s)
	}
	return nil
}

// Expired 报告会话是否过期。
func (s *Session) Expired() bool {
	if s.ExpiresAt == nil {
		return false
	}
	now := time.Now().Unix()
	if now < *s.ExpiresAt {
		return false
	}
	logger.Warnf("登录会话已过期：now=%d，expires_at=%d", now, *s.ExpiresAt)
	return true
}

// playbackSession 返回取源可用的登录会话；未登录或已过期时为 nil，按游客取源。
func playbackSession() *Session {
	if s := current.Load(); s != nil && s.AccessToken != "" && !s.Expired() {
		return s
	}
	return nil
}
