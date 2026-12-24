package playlist

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"karamas/core/parallel"
)

// emptyListHash 还没有同步过歌单时，请求点歌台使用的哈希。
const emptyListHash = "EMPTY_LIST_HASH"

// State 最近一次同步得到的房间状态。
type State struct {
	Queued, Sung int
	// SyncError 重试耗尽或定时同步连续失败后的说明，同步成功后清空。
	SyncError string
}

// Manager 一个房间的歌单。
//
// 加锁顺序：syncing、Gate、mu。
type Manager struct {
	// Gate 设备当前歌曲和进度保护，与房间歌单的当前歌分开记录。
	Gate *Gate

	baseURL, roomID string
	onSong          func(url string)

	// syncing 串行后台同步和手动刷新，并保护 handled。
	syncing parallel.Lock
	// handled 已处理过的房间当前歌曲，换成别的歌才通知起播。
	handled *Song
	// wake 要求后台再用 HTTP 同步一次。
	wake chan struct{}
	// summaries 最新一份还没处理的 WebSocket 摘要。
	summaries chan *summary
	online    atomic.Bool

	mu   sync.Mutex
	hash string
	// room 房间歌单的当前歌曲；next 是待唱队首，取走后等下次同步再写入，与 hash 来自同一份歌单。
	room, next *Song
	state      State
	// failures 定时同步连续失败的次数。
	failures int
	// waiting 正在排队的手动刷新数；interrupt 中止正在进行的后台请求。
	waiting   int
	interrupt func()
	// advance 还没有得到点歌台确认的提前换歌，没有时为 nil。
	advance *advance
}

// NewManager 创建歌单管理器。房间换歌时调用 onSong，调用时不持有 Gate 的锁，onSong 不得阻塞。
func NewManager(baseURL, roomID string, onSong func(url string)) *Manager {
	return &Manager{
		Gate:      newGate(),
		baseURL:   strings.TrimRight(baseURL, "/"),
		roomID:    roomID,
		onSong:    onSong,
		syncing:   parallel.NewLock(),
		wake:      make(chan struct{}, 1),
		summaries: make(chan *summary, 1),
		interrupt: func() {},
	}
}

// State 返回最近同步的房间状态。
func (m *Manager) State() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

func (m *Manager) currentHash() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hashLocked()
}

func (m *Manager) hashLocked() string {
	if m.hash == "" {
		return emptyListHash
	}
	return m.hash
}

// endpoint 返回点歌台接口的地址。
func (m *Manager) endpoint(path string, query url.Values) string {
	if query == nil {
		query = url.Values{}
	}
	query.Set("roomId", m.roomID)
	return m.baseURL + "/api/" + path + "?" + query.Encode()
}

func (m *Manager) requestSync() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// apply 写入一份歌单并处理换歌，nil 表示歌单没有变化。调用方须持有 syncing。
func (m *Manager) apply(update *summary) {
	if song := m.update(update); song != nil {
		m.onSong(song.URL)
	}
}

// update 在 Gate 的锁内一次更新房间和设备的歌曲，返回要通知起播的歌。
func (m *Manager) update(update *summary) *Song {
	m.Gate.Lock()
	defer m.Gate.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if update != nil {
		logger.Infof("新的hash: %s", update.hash)
		// 房间换歌时设备随之换歌，并屏蔽旧进度；设备已在放这首（提前换歌）时只更新标题和点歌人。
		if !same(m.room, update.singing) || same(m.Gate.song, update.singing) {
			m.Gate.SwitchTo(update.singing)
		}
		m.hash, m.room, m.next = update.hash, update.singing, update.next
		m.state.Queued, m.state.Sung = update.queued, update.sung
	}
	m.failures, m.state.SyncError = 0, ""

	if !same(m.room, m.handled) {
		// 房间换了歌，未完成的切歌请求不再需要。设备已在放这首时，起播方会跳过。
		m.finishAdvanceLocked()
		m.handled = m.room
		return m.room
	}
	a := m.advance
	if a == nil || !a.rejected {
		return nil
	}
	// 房间仍是原来的歌，但提前换歌没有得到确认：设备在放的歌可能与房间不一致。
	if same(m.Gate.song, m.room) {
		m.finishAdvanceLocked()
		return nil
	}
	if !a.repeated {
		// 用最新歌单再请求一次下一首，房间切走后按换歌处理。
		logger.Infof("提前换歌未确认，用最新歌单再请求一次下一首")
		a.repeated, a.rejected = true, false
		go m.confirmAdvance(a, m.hashLocked())
		return nil
	}
	logger.Warnf("切歌未能生效，重新投屏房间当前歌曲")
	m.finishAdvanceLocked()
	// 房间并没有换歌，已停止投屏时保持停止。
	halted := m.Gate.halted
	m.Gate.SwitchTo(m.room)
	m.Gate.halted = halted
	return m.room
}

// advance 一次提前换歌：设备先放下一首，同时请求点歌台切歌。
type advance struct {
	ctx    context.Context
	cancel context.CancelFunc
	// repeated 已用最新歌单再请求过一次；rejected 点歌台没有确认，等同步核对。
	repeated, rejected bool
}

func (m *Manager) finishAdvanceLocked() {
	if m.advance != nil {
		m.advance.cancel()
		m.advance = nil
	}
}

// AdvanceLocked 歌曲播完时在后台请求切歌，ctx 结束时放弃。调用方须持有 Gate 的锁。
// 已知待唱队首时，设备立即换到这首并返回它，由调用方起播；否则返回 nil，等房间同步。
func (m *Manager) AdvanceLocked(ctx context.Context) *Song {
	ctx, cancel := context.WithCancel(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	next, hash := m.next, m.hashLocked()
	if next == nil {
		m.Gate.cancelAdvance()
		m.Gate.cancelAdvance = cancel
		go func() {
			defer cancel()
			if err := m.switchUntilAnswered(ctx, hash); err != nil && ctx.Err() == nil {
				// 上次请求可能已经生效，只是响应丢了，重试才被拒绝。以同步到的歌单为准。
				logger.Infof("自动切歌请求已结束，等待歌单同步: %v", err)
			}
		}()
		return nil
	}
	m.next = nil
	m.finishAdvanceLocked()
	m.advance = &advance{ctx: ctx, cancel: cancel}
	go m.confirmAdvance(m.advance, hash)
	m.Gate.SwitchTo(next)
	return next
}

// confirmAdvance 请求点歌台切歌，没有确认时唤醒同步核对。
func (m *Manager) confirmAdvance(a *advance, hash string) {
	err := m.switchUntilAnswered(a.ctx, hash)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.advance != a {
		return
	}
	if err == nil {
		m.finishAdvanceLocked()
		return
	}
	if a.ctx.Err() == nil {
		logger.Infof("提前换歌未确认，等待歌单同步核对: %v", err)
		a.rejected = true
		m.requestSync()
	}
}
