package playlist

import (
	"sync"
	"time"
)

const (
	// staleProgressWindow DLNA 设备起播后，仍可能读到上一首进度的时间。
	staleProgressWindow = 3 * time.Second
	// endMargin 离结束不超过这么多秒时自动切歌。
	endMargin = 2
)

type phase int

const (
	phaseReady phase = iota
	// phaseAwaiting 已换歌，设备还没有确认起播。
	phaseAwaiting
	phaseFailed
	// phaseProtected 设备已起播，等它的进度回到开头或 protectUntil。
	phaseProtected
)

// Gate 记录设备正在播放（或正要播放）的歌曲，过滤切歌前后不可信的进度。
//
// 除 Lock 和 Unlock 外的方法都要求调用方持有锁；引擎需要在同一把锁内组合多个操作。
type Gate struct {
	sync.Mutex
	song *Song
	// current、total 最近的有效进度，没有时为 -1。
	current, total int
	// lastCurrent 最近读到的位置，换歌后仍保留；baseline 是换歌前的位置，用来识别进度回到开头。没有时为 -1。
	lastCurrent, baseline int
	phase                 phase
	protectUntil          time.Time
	halted                bool
	revision              uint64
	// advanced 本次播放已触发过自动切歌，起播成功后才重新启用。
	advanced bool
	// cancelAdvance 取消不知道下一首时发出的切歌请求，设备重新起播后不能再切。
	cancelAdvance func()
}

func newGate() *Gate {
	return &Gate{current: -1, total: -1, lastCurrent: -1, baseline: -1, cancelAdvance: func() {}}
}

// Revision 歌曲或播放实例变化时递增，用于丢弃变化前发出的查询。
func (g *Gate) Revision() uint64 { return g.revision }

// Song 返回设备当前歌曲，没有时为 nil。
func (g *Gate) Song() *Song { return g.song }

// SwitchTo 设备换到指定歌曲；与当前歌不同时屏蔽旧进度，相同时只更新标题和点歌人。nil 表示没有歌曲。
func (g *Gate) SwitchTo(song *Song) {
	if !same(g.song, song) {
		g.await()
		g.halted = false
	}
	g.song = song
}

// await 等待设备确认起播，期间屏蔽进度。
func (g *Gate) await() {
	if g.phase != phaseAwaiting {
		g.baseline = g.lastCurrent
	}
	g.phase = phaseAwaiting
	g.current, g.total = -1, -1
	g.revision++
}

// Progress 返回最近的有效进度，没有时两项均为 -1。查询失败时保留上次的值，直到歌曲或播放实例改变。
func (g *Gate) Progress() (current, total int) { return g.current, g.total }

// Confirmed 报告设备是否已确认在播放这首歌。
func (g *Gate) Confirmed(url string) bool {
	return g.song != nil && g.song.URL == url && (g.phase == phaseReady || g.phase == phaseProtected)
}

// PlayToken 返回起播 url 使用的确认标识；当前歌曲不是它时 ok 为 false。
func (g *Gate) PlayToken(url string) (token uint64, ok bool) {
	return g.revision, g.song != nil && g.song.URL == url
}

// BeginRecast 开始重新投屏，没有歌曲时 ok 为 false。
func (g *Gate) BeginRecast() (url string, token uint64, ok bool) {
	if g.song == nil {
		return "", 0, false
	}
	g.await()
	g.cancelAdvance()
	return g.song.URL, g.revision, true
}

// PlaySucceeded 确认起播成功并重新启用自动切歌；token 已失效时返回 false。
// hardwareProgress 表示进度来自设备，起播后的短时间内仍可能读到上一首的进度。
func (g *Gate) PlaySucceeded(token uint64, hardwareProgress bool, now time.Time) bool {
	if token != g.revision || g.song == nil {
		return false
	}
	g.halted = false
	g.phase = phaseReady
	if hardwareProgress {
		g.phase, g.protectUntil = phaseProtected, now.Add(staleProgressWindow)
	}
	g.current, g.total, g.lastCurrent = -1, -1, 0
	g.advanced = false
	g.cancelAdvance()
	g.revision++
	return true
}

// PlayFailed 标记起播失败，继续屏蔽旧播放器的事件，直到恢复播放或换歌。
func (g *Gate) PlayFailed(token uint64) {
	if g.revision == token && g.song != nil {
		g.phase = phaseFailed
	}
}

// ConfirmResume 起播失败后恢复播放成功，解除等待状态。
func (g *Gate) ConfirmResume() {
	if g.phase == phaseFailed {
		g.PlaySucceeded(g.revision, false, time.Time{})
	}
}

// SeekSucceeded 定位成功后立即更新显示进度。
func (g *Gate) SeekSucceeded(revision uint64, seconds int) {
	if revision == g.revision && g.total >= 0 {
		g.current, g.lastCurrent = seconds, seconds
	}
}

// Halt 停止投屏后屏蔽进度和自动切歌，直到换歌或重新起播。
func (g *Gate) Halt() {
	g.halted = true
	g.current = -1
	g.revision++
	g.cancelAdvance()
}

// Halted 报告是否已停止投屏。
func (g *Gate) Halted() bool { return g.halted }

// Filter 过滤一次采样，不可信时返回 -1。
func (g *Gate) Filter(revision uint64, current, total int) (int, int) {
	if g.halted || revision != g.revision || g.song == nil || current < 0 || total < 0 {
		return -1, -1
	}
	switch g.phase {
	case phaseAwaiting, phaseFailed:
		return -1, -1
	case phaseProtected:
		// 0 也算回到开头，上一首可能同样停在 0。
		if current != 0 && current >= g.baseline && time.Now().Before(g.protectUntil) {
			g.current, g.total = 0, total
			return 0, total
		}
		g.phase = phaseReady
		// 作废首个可信采样之前发出的其他查询。
		g.revision++
	}
	g.current, g.total, g.lastCurrent = current, total, current
	return current, total
}

// ObserveProgress 报告进度是否首次到达自动切歌的位置。
func (g *Gate) ObserveProgress(current, total int) bool {
	return current > 5 && total > 0 && total-current <= endMargin && g.ObserveFinished()
}

// ObserveFinished 报告播放端给出的结束状态是否应触发自动切歌，也适用于很短的曲目。
func (g *Gate) ObserveFinished() bool {
	if g.advanced {
		return false
	}
	g.advanced = true
	return true
}
