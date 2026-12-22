package playlist

import (
	"testing"
	"testing/synctest"
	"time"
)

var (
	songA = &Song{ID: "A", URL: "video-A"}
	songB = &Song{ID: "B", URL: "video-B"}
	songC = &Song{ID: "C", URL: "video-C"}
)

func expectSample(t *testing.T, g *Gate, revision uint64, current, total, wantCurrent, wantTotal int) {
	t.Helper()
	if c, d := g.Filter(revision, current, total); c != wantCurrent || d != wantTotal {
		t.Errorf("采样 %d/%d 得到 %d/%d，应为 %d/%d", current, total, c, d, wantCurrent, wantTotal)
	}
}

func confirm(t *testing.T, g *Gate, hardware bool) {
	t.Helper()
	if !g.PlaySucceeded(g.Revision(), hardware, time.Now()) {
		t.Fatal("起播确认被拒绝")
	}
}

// playingGate 设备已确认在播 A，位置为 current。
func playingGate(t *testing.T, current int) *Gate {
	t.Helper()
	g := newGate()
	g.SwitchTo(songA)
	confirm(t, g, false)
	expectSample(t, g, g.Revision(), current, 300, current, 300)
	return g
}

// 保护期从设备确认起播开始计时，歌单换歌后等多久都不放行旧进度。
func TestProtectionStartsWhenDevicePlays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := playingGate(t, 298)
		g.SwitchTo(songB)
		time.Sleep(10 * time.Second)
		expectSample(t, g, g.Revision(), 298, 180, -1, -1)
		confirm(t, g, true)
		time.Sleep(staleProgressWindow - time.Millisecond)
		expectSample(t, g, g.Revision(), 298, 180, 0, 180)
		time.Sleep(time.Millisecond)
		expectSample(t, g, g.Revision(), 298, 180, 298, 180)
	})
}

func TestRewindEndsProtection(t *testing.T) {
	for _, c := range []struct{ old, new int }{{0, 0}, {1, 0}, {2, 1}, {298, 1}} {
		g := playingGate(t, c.old)
		g.SwitchTo(songB)
		confirm(t, g, true)
		query := g.Revision()
		expectSample(t, g, query, c.new, 180, c.new, 180)
		// 回到开头之前发出的查询可能带着旧进度，更晚才返回。
		expectSample(t, g, query, 298, 180, -1, -1)
	}
}

// 没有换歌前的位置可比较时，等保护期结束；查询失败不能当成回到 0。
func TestProtectionWithoutBaselineExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		g.SwitchTo(songA)
		confirm(t, g, true)
		expectSample(t, g, g.Revision(), -1, -1, -1, -1)
		expectSample(t, g, g.Revision(), 0, -1, -1, -1)
		expectSample(t, g, g.Revision(), 100, 300, 0, 300)
		time.Sleep(staleProgressWindow)
		expectSample(t, g, g.Revision(), 100, 300, 100, 300)
	})
}

// 本地计时的投屏器起播后立即归零，不需要保护期。
func TestSimulatedProgressIsTrustedAtOnce(t *testing.T) {
	g := playingGate(t, 0)
	g.SwitchTo(songB)
	confirm(t, g, false)
	expectSample(t, g, g.Revision(), 1, 180, 1, 180)
}

func TestConsecutiveSwitchesIgnoreOldResults(t *testing.T) {
	g := playingGate(t, 1)
	g.SwitchTo(songB)
	old := g.Revision()
	g.SwitchTo(songC)
	latest := g.Revision()
	if g.PlaySucceeded(old, true, time.Now()) {
		t.Error("旧的起播确认了新歌")
	}
	expectSample(t, g, old, 0, 180, -1, -1)
	confirm(t, g, true)
	expectSample(t, g, latest, 298, 300, -1, -1)
	expectSample(t, g, g.Revision(), 0, 180, 0, 180)
}

func TestSameSongUpdateKeepsPlayback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := playingGate(t, 240)
		g.SwitchTo(songB)
		confirm(t, g, true)
		if !g.ObserveProgress(180, 180) {
			t.Fatal("播完时没有切歌")
		}
		revision := g.Revision()
		g.SwitchTo(&Song{ID: "B", URL: "video-B", Title: "新标题"})
		if g.Revision() != revision || g.Song().Title != "新标题" {
			t.Errorf("版本 %d → %d，标题 %q", revision, g.Revision(), g.Song().Title)
		}
		if g.ObserveProgress(180, 180) {
			t.Error("只更新标题却重新启用了自动切歌")
		}
		time.Sleep(staleProgressWindow)
		expectSample(t, g, g.Revision(), 240, 300, 240, 300)
	})
}

func TestHaltMasksUntilNextPlayback(t *testing.T) {
	g := playingGate(t, 60)
	g.Halt()
	expectSample(t, g, g.Revision(), 61, 300, -1, -1)
	if current, total := g.Progress(); current != -1 || total != 300 {
		t.Errorf("停止后显示 %d/%d", current, total)
	}
	g.SwitchTo(songA)
	if !g.Halted() || !g.Confirmed("video-A") {
		t.Error("同一首歌的歌单更新改变了停止状态")
	}
	g.SwitchTo(songB)
	if g.Halted() {
		t.Error("换歌后仍是停止状态")
	}
	g.Halt()
	if url, _, ok := g.BeginRecast(); !ok || url != "video-B" || !g.Halted() {
		t.Error("设备确认之前就解除了停止状态")
	}
	confirm(t, g, false)
	if g.Halted() {
		t.Error("重新起播后仍是停止状态")
	}
}

// 本机起播失败后，用户在播放器上直接恢复播放也算起播成功。
func TestResumeAfterFailedPlayback(t *testing.T) {
	g := playingGate(t, 240)
	g.SwitchTo(songB)
	g.PlayFailed(g.Revision())
	expectSample(t, g, g.Revision(), 0, 180, -1, -1)
	g.ConfirmResume()
	expectSample(t, g, g.Revision(), 1, 180, 1, 180)
	revision := g.Revision()
	if g.ConfirmResume(); g.Revision() != revision {
		t.Error("正常播放时的恢复被当成了重新起播")
	}
}

func TestSeekUpdatesProgressAtOnce(t *testing.T) {
	g := playingGate(t, 60)
	old := g.Revision()
	g.SeekSucceeded(old, 200)
	if current, total := g.Progress(); current != 200 || total != 300 {
		t.Errorf("定位后显示 %d/%d", current, total)
	}
	g.SwitchTo(songB)
	if g.SeekSucceeded(old, 30); g.current != -1 {
		t.Error("上一首的定位影响了新歌")
	}
}

// 设备可能一直停在末尾、来回抖动或换成下一首的时长，都只能切一次歌，起播成功后才重新启用。
func TestAutoAdvanceFiresOncePerPlayback(t *testing.T) {
	g := playingGate(t, 0)
	if g.ObserveProgress(300-endMargin-1, 300) {
		t.Fatal("没到末尾就切歌")
	}
	// 采样可能错过末尾。
	if !g.ObserveProgress(301, 300) {
		t.Fatal("播完时没有切歌")
	}
	for _, c := range []struct{ current, total int }{{300, 300}, {299, 300}, {-1, -1}, {0, 0}, {1, 180}, {180, 180}, {301, 600}} {
		if g.ObserveProgress(c.current, c.total) {
			t.Errorf("%d/%d 重复切歌", c.current, c.total)
		}
	}
	if g.ObserveFinished() {
		t.Error("结束事件重复切歌")
	}
	g.SwitchTo(songB)
	confirm(t, g, false)
	if !g.ObserveProgress(300, 300) {
		t.Error("起播成功后没有重新启用自动切歌")
	}
}

// 不足 6 秒的曲目从开头就在末尾范围内，只能由播放器的结束事件触发。
func TestShortSongAdvancesOnFinish(t *testing.T) {
	g := playingGate(t, 0)
	if g.ObserveProgress(4, 5) {
		t.Error("短曲目还没播完就切歌")
	}
	if !g.ObserveFinished() {
		t.Error("短曲目播完没有切歌")
	}
}
