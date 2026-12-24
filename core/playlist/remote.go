package playlist

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"

	"karamas/core/parallel"
)

// remoteConfirmTimeout 切换遥控后等待点歌台确认的时间。
const remoteConfirmTimeout = 10 * time.Second

// RemotePhase 网页遥控的注册阶段。
type RemotePhase int

const (
	RemoteDisconnected RemotePhase = iota
	RemotePending
	RemoteDisabled
	RemoteRegistered
	RemoteFailed
)

// RemoteStatus 网页遥控的注册状态。
type RemoteStatus struct {
	Phase RemotePhase
	// SessionID 只在 RemoteRegistered 时有值。
	SessionID string
	// Message 只在 RemoteFailed 时有值。
	Message string
}

// RemoteCommand 网页遥控发来的命令。
type RemoteCommand struct {
	SessionID string
	Command   string
	Payload   map[string]any
}

// registration 本次连接与点歌台之间的注册进展。
type registration int

const (
	unregistered registration = iota
	registering
	registered
	unregistering
)

type remoteState struct {
	enabled bool
	status  RemoteStatus
	// registration 与 status 分开：请求出错时 status 变为失败，点歌台一侧的进展不变。
	registration registration
}

type remoteFrame struct {
	sessionID string
	data      []byte
}

// Remote 网页遥控，与歌单同步共用一条 WebSocket 连接。断线后保留开关，重连时重新注册。
type Remote struct {
	register []byte
	commands chan RemoteCommand
	// frames 最新一帧还没发送的播放状态。
	frames chan remoteFrame
	// switching 串行开关切换，避免后一次切换影响前一次等待的结果。
	switching parallel.Lock

	mu      sync.Mutex
	state   remoteState
	changed chan struct{}
}

// NewRemote 创建遥控入口；registration 是每次建连后发送的注册帧。
func NewRemote(registration []byte, enabled bool) *Remote {
	return &Remote{
		register:  registration,
		commands:  make(chan RemoteCommand, 64),
		frames:    make(chan remoteFrame, 1),
		switching: parallel.NewLock(),
		state:     remoteState{enabled: enabled},
		changed:   make(chan struct{}),
	}
}

// update 在锁内修改状态，有变化时通知等待者。
func (r *Remote) update(apply func(*remoteState)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	before := r.state
	apply(&r.state)
	if r.state != before {
		close(r.changed)
		r.changed = make(chan struct{})
	}
}

func (r *Remote) load() (remoteState, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state, r.changed
}

func (r *Remote) enabled() bool {
	state, _ := r.load()
	return state.enabled
}

// Status 返回当前状态，通道在下一次变化时关闭。
func (r *Remote) Status() (RemoteStatus, <-chan struct{}) {
	state, changed := r.load()
	return state.status, changed
}

// Accepts 报告会话是否仍有效，用于丢弃停用或重连前的命令。
func (r *Remote) Accepts(sessionID string) bool {
	state, _ := r.load()
	return state.enabled && state.status == RemoteStatus{Phase: RemoteRegistered, SessionID: sessionID}
}

// Commands 收到的遥控命令。
func (r *Remote) Commands() <-chan RemoteCommand { return r.commands }

// Publish 上报播放状态帧，只保留最新一帧；会话已变化时丢弃。
func (r *Remote) Publish(sessionID string, frame []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-r.frames:
	default:
	}
	r.frames <- remoteFrame{sessionID, frame}
}

// SetEnabled 切换遥控并等待点歌台确认；断线时只保存，建连后生效。启用失败时恢复为停用。
func (r *Remote) SetEnabled(ctx context.Context, enabled bool) error {
	if enabled && polling() {
		return errors.New("HTTP 轮询模式不支持网页遥控")
	}
	if err := r.switching.Lock(ctx); err != nil {
		return err
	}
	defer r.switching.Unlock()
	done := false
	r.update(func(s *remoteState) {
		done = s.status.Phase == RemoteDisconnected || enabled && s.enabled && s.status.Phase == RemoteRegistered
		s.enabled = enabled
		if !done {
			s.status = RemoteStatus{Phase: RemotePending}
		}
	})
	if done {
		return nil
	}
	err := r.confirm(ctx, enabled)
	if err != nil && enabled {
		r.update(func(s *remoteState) {
			s.enabled = false
			if s.status.Phase != RemoteDisconnected {
				s.status = RemoteStatus{Phase: RemotePending}
			}
		})
	}
	return err
}

func (r *Remote) confirm(ctx context.Context, enabled bool) error {
	timeout := time.NewTimer(remoteConfirmTimeout)
	defer timeout.Stop()
	want := RemoteDisabled
	if enabled {
		want = RemoteRegistered
	}
	for {
		status, changed := r.Status()
		switch status.Phase {
		case want, RemoteDisconnected:
			return nil
		case RemoteFailed:
			return errors.New(status.Message)
		}
		select {
		case <-changed:
		case <-timeout.C:
			return errors.New("等待网页遥控服务端确认超时")
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// reset 在建连和断线时清掉注册进展。
func (r *Remote) reset(phase RemotePhase) {
	r.update(func(s *remoteState) {
		s.registration, s.status = unregistered, RemoteStatus{Phase: phase}
	})
}

// step 按开关推进注册，返回要发送的帧。等待点歌台回应期间不发送，回应后再按最新的开关继续。
func (r *Remote) step() (frame []byte) {
	r.update(func(s *remoteState) {
		switch {
		case s.enabled && s.registration == unregistered:
			s.registration, frame = registering, r.register
		case !s.enabled && (s.registration == registering || s.registration == registered):
			s.registration, frame = unregistering, []byte(`{"v":1,"type":"remote:unregister"}`)
		case !s.enabled && s.registration == unregistered:
			s.status = RemoteStatus{Phase: RemoteDisabled}
			return
		default:
			return
		}
		s.status = RemoteStatus{Phase: RemotePending}
	})
	return frame
}

// serve 发送注册请求和播放状态，直到连接断开。
func (r *Remote) serve(ctx context.Context, conn *websocket.Conn) error {
	for {
		_, changed := r.load()
		frame := r.step()
		if frame == nil {
			select {
			case <-ctx.Done():
				return nil
			case <-changed:
				continue
			case latest := <-r.frames:
				if !r.Accepts(latest.sessionID) {
					continue
				}
				frame = latest.data
			}
		}
		write, cancel := context.WithTimeout(ctx, wsReplyTimeout)
		err := conn.Write(write, websocket.MessageText, frame)
		cancel()
		if err != nil {
			return fmt.Errorf("发送失败：%w", err)
		}
	}
}

// receive 处理点歌台发来的遥控消息。
func (r *Remote) receive(msg *message) {
	switch msg.Type {
	case "remote:registered":
		r.update(func(s *remoteState) {
			if s.registration != registering || msg.SessionID == "" {
				return
			}
			s.registration = registered
			// 等待期间已停用时，由 step 接着注销。
			if s.enabled {
				s.status = RemoteStatus{Phase: RemoteRegistered, SessionID: msg.SessionID}
			}
		})
	case "remote:unregistered":
		r.update(func(s *remoteState) {
			if s.registration == unregistering {
				s.registration, s.status = unregistered, RemoteStatus{Phase: RemoteDisabled}
			}
		})
	case "remote:error":
		text := msg.Msg
		if text == "" {
			text = "网页遥控请求失败"
		}
		logger.Warnf("网页遥控请求失败: %s", text)
		r.update(func(s *remoteState) { s.status = RemoteStatus{Phase: RemoteFailed, Message: text} })
	case "remote:command":
		if !r.Accepts(msg.SessionID) {
			return
		}
		select {
		case r.commands <- RemoteCommand{msg.SessionID, msg.Command, msg.Payload}:
		default:
			logger.Warnf("待执行的遥控命令过多，已丢弃 %s", msg.Command)
		}
	}
}
