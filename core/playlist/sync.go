package playlist

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	fetchRetries = 3
	// failureThreshold 定时同步连续失败这么多次才提示用户。
	failureThreshold = 3

	pollingInterval       = 300 * time.Millisecond
	offlineSyncInterval   = 5 * time.Second
	defaultOnlineInterval = 30 * time.Second

	wsConnectTimeout = 10 * time.Second
	wsReconnectDelay = 3 * time.Second
	wsPingInterval   = 20 * time.Second
	// wsReplyTimeout 等待写入完成或对方回应心跳的时间。
	wsReplyTimeout  = 10 * time.Second
	wsMaxFrameBytes = 1 << 20
)

// polling 报告是否用 HTTP 轮询代替 WebSocket，由环境变量 KTV_SYNC_MODE 指定。
func polling() bool { return strings.EqualFold(os.Getenv("KTV_SYNC_MODE"), "POLLING") }

// Run 同步歌单直到 ctx 取消。remote 为 nil 时不接入网页遥控。
func (m *Manager) Run(ctx context.Context, remote *Remote) {
	if polling() {
		logger.Infof("播放列表同步模式: POLLING")
		if remote != nil && remote.enabled() {
			logger.Warnf("HTTP 轮询模式不承载遥控协议，网页遥控不可用")
		}
		m.poll(ctx)
		return
	}
	logger.Infof("播放列表同步模式: WS")
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.connect(ctx, remote)
	}()
	m.follow(ctx)
	<-done
}

// poll 定时用 HTTP 同步。
func (m *Manager) poll(ctx context.Context) {
	ticker := time.NewTicker(pollingInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		m.syncHTTP(ctx, true)
		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-m.wake:
		}
	}
}

// follow 按 WebSocket 通知同步，并定时用 HTTP 核对。
func (m *Manager) follow(ctx context.Context) {
	online := defaultOnlineInterval
	if seconds, err := strconv.Atoi(os.Getenv("KEEP_ALIVE_INTERVAL")); err == nil && seconds > 0 {
		online = time.Duration(seconds) * time.Second
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	// 进房先拉一次歌单。
	retry := true
	for {
		select {
		case <-ctx.Done():
			return
		case s := <-m.summaries:
			// 频繁的摘要更新不能推迟 HTTP 核对，不重新计时。
			if m.lockSync(ctx) == nil {
				m.applySummary(s)
				m.unlockSync()
			}
			continue
		case <-m.wake:
			retry = true
		case <-timer.C:
		}
		m.syncHTTP(ctx, retry)
		retry = false
		// 请求结束后再计时，避免慢请求结束后立刻补跑。
		if m.online.Load() {
			timer.Reset(online)
		} else {
			timer.Reset(offlineSyncInterval)
		}
	}
}

func (m *Manager) lockSync(ctx context.Context) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	select {
	case m.syncing <- struct{}{}:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (m *Manager) unlockSync() { <-m.syncing }

// applySummary 应用 WebSocket 摘要。排队期间可能已通过 HTTP 同步到同一份歌单，或连续更新又回到了当前歌单。
func (m *Manager) applySummary(s *summary) {
	if s.hash == m.currentHash() {
		s = nil
	}
	m.apply(s)
}

// Refresh 立即同步一次，优先于后台同步；失败只返回错误，不重试。
func (m *Manager) Refresh(ctx context.Context) error {
	m.mu.Lock()
	m.waiting++
	m.interrupt()
	m.mu.Unlock()
	err := m.lockSync(ctx)
	m.mu.Lock()
	m.waiting--
	m.mu.Unlock()
	if err != nil {
		return err
	}
	defer m.unlockSync()
	update, err := m.fetch(ctx)
	if err != nil {
		return fmt.Errorf("拉取歌单失败：%w", err)
	}
	m.apply(update)
	return nil
}

// syncHTTP 后台用 HTTP 同步一次。定时同步不重试，留到下个周期，避免挡住新的通知。
//
// 请求期间收到摘要时改用摘要，有手动刷新排队时让给它；两种情况都不算失败。
// 中止只作用于请求和重试等待，开始写入后手动刷新仍要等本轮完成。
func (m *Manager) syncHTTP(ctx context.Context, retry bool) {
	if m.lockSync(ctx) != nil {
		return
	}
	defer m.unlockSync()

	request, cancel := context.WithCancel(ctx)
	defer cancel()
	m.mu.Lock()
	m.interrupt = cancel
	waiting := m.waiting > 0
	m.mu.Unlock()
	// 登记之后才检查，登记之前到达的摘要和刷新不会漏掉。
	var update *summary
	var err error
	if !waiting && len(m.summaries) == 0 {
		update, err = m.fetchWithRetry(request, retry)
	}
	m.mu.Lock()
	m.interrupt = func() {}
	waiting = m.waiting > 0
	m.mu.Unlock()
	if waiting || ctx.Err() != nil {
		return
	}
	select {
	case s := <-m.summaries:
		m.applySummary(s)
		return
	default:
	}
	if err != nil {
		m.reportFailure(err, retry)
		return
	}
	m.apply(update)
}

func (m *Manager) fetchWithRetry(ctx context.Context, retry bool) (*summary, error) {
	for attempt := 1; ; attempt++ {
		update, err := m.fetch(ctx)
		if err == nil || !retry || attempt > fetchRetries || ctx.Err() != nil {
			return update, err
		}
		logger.Warnf("拉取歌单失败，1 秒后重试（%d/%d）：%v", attempt, fetchRetries, err)
		if err := sleep(ctx, retryInterval); err != nil {
			return nil, err
		}
	}
}

func (m *Manager) reportFailure(err error, retried bool) {
	logger.Warnf("同步歌单失败: %v", err)
	m.mu.Lock()
	defer m.mu.Unlock()
	if retried {
		m.state.SyncError = fmt.Sprintf("拉取歌单失败，重试 %d 次后仍未成功，请检查网络或稍后重连。详情：%v", fetchRetries, err)
		return
	}
	m.failures++
	if m.failures >= failureThreshold {
		m.state.SyncError = fmt.Sprintf("定时同步歌单连续失败 %d 次，请检查网络或稍后重连。详情：%v", m.failures, err)
	}
}

// message 点歌台发来的 WebSocket 消息。
type message struct {
	Type    string          `json:"type"`
	Hash    string          `json:"hash"`
	Summary json.RawMessage `json:"summary"`
	// 以下为网页遥控的字段。
	SessionID string         `json:"sessionId"`
	Msg       string         `json:"msg"`
	Command   string         `json:"command"`
	Payload   map[string]any `json:"payload"`
}

// receiveUpdate 记下歌单通知。积压的多份通知只处理最新一份；没有可用摘要时改用 HTTP。
func (m *Manager) receiveUpdate(msg *message) {
	replaced := false
	select {
	case <-m.summaries:
		replaced = true
	default:
	}
	if msg.Summary == nil && !replaced && msg.Hash == m.currentHash() {
		return
	}
	var s *summary
	if msg.Summary != nil {
		var err error
		if s, err = parseSummary(msg.Hash, msg.Summary); err != nil {
			logger.Warnf("WS 歌单摘要无效，改用 HTTP 同步: %v", err)
		}
	}
	logger.Infof("收到 WS UPDATE，hash=%s，包含摘要=%t", msg.Hash, s != nil)
	if s == nil {
		m.requestSync()
		return
	}
	m.summaries <- s
	m.mu.Lock()
	m.interrupt()
	m.mu.Unlock()
}

// connect 保持 WebSocket 连接，断开后重连。
func (m *Manager) connect(ctx context.Context, remote *Remote) {
	for {
		if err := m.session(ctx, remote); ctx.Err() == nil {
			logger.Warnf("WebSocket 已断开，准备重连: %v", err)
		}
		if sleep(ctx, wsReconnectDelay) != nil {
			return
		}
	}
}

// session 建立一次连接并处理消息，直到断开。连接状态变化时唤醒 HTTP 同步，补上断线期间的变化。
func (m *Manager) session(ctx context.Context, remote *Remote) error {
	// 任何消息都能证明服务端仍在响应，不要求一定是 Pong。
	var received atomic.Int64
	query := url.Values{"nickname": {os.Getenv("KTV_NICKNAME")}, "features": {"summary"}}
	dial, cancelDial := context.WithTimeout(ctx, wsConnectTimeout)
	conn, _, err := websocket.Dial(dial, m.endpoint("ws", query), &websocket.DialOptions{
		HTTPClient:     client,
		HTTPHeader:     http.Header{"User-Agent": {UserAgent()}},
		OnPingReceived: func(context.Context, []byte) bool { received.Add(1); return true },
	})
	cancelDial()
	if err != nil {
		return fmt.Errorf("建连失败：%w", err)
	}
	conn.SetReadLimit(wsMaxFrameBytes)
	logger.Infof("WebSocket connected for room %s", m.roomID)

	ctx, cancel := context.WithCancelCause(ctx)
	var tasks sync.WaitGroup
	m.online.Store(true)
	m.requestSync()
	tasks.Go(func() { cancel(keepAlive(ctx, conn, &received)) })
	if remote != nil {
		remote.reset(RemoteDisabled)
		tasks.Go(func() { cancel(remote.serve(ctx, conn)) })
	}
	defer func() {
		cancel(nil)
		conn.CloseNow()
		// 等遥控任务退出再标记断线，否则它会重新开始注册。
		tasks.Wait()
		if remote != nil {
			remote.reset(RemoteDisconnected)
		}
		m.online.Store(false)
		m.requestSync()
	}()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				err = cause
			}
			return err
		}
		received.Add(1)
		var msg message
		if err := json.Unmarshal(data, &msg); err != nil {
			logger.Errorf("解析 JSON 失败: %v", err)
			continue
		}
		if msg.Type == "UPDATE" {
			m.receiveUpdate(&msg)
		} else if remote != nil {
			remote.receive(&msg)
		}
	}
}

// keepAlive 定时发送心跳，对方在期限内没有任何消息时返回错误。
func keepAlive(ctx context.Context, conn *websocket.Conn, received *atomic.Int64) error {
	ticker := time.NewTicker(wsPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		before := received.Load()
		reply, cancel := context.WithTimeout(ctx, wsReplyTimeout)
		err := conn.Ping(reply)
		cancel()
		if err != nil && ctx.Err() == nil && received.Load() == before {
			return fmt.Errorf("心跳没有回应：%w", err)
		}
	}
}
