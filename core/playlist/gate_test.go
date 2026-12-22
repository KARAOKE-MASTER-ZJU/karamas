package playlist

import (
	"testing"
	"testing/synctest"
)

var (
	songA = &Song{ID: "A", URL: "video-A"}
	songB = &Song{ID: "B", URL: "video-B"}
	songC = &Song{ID: "C", URL: "video-C"}
)

func expectSample(t *testing.T, g *Gate, current, total, wantCurrent, wantTotal int) {
	t.Helper()
	if c, d := g.Filter(current, total); c != wantCurrent || d != wantTotal {
		t.Errorf("采样 %d/%d 得到 %d/%d，应为 %d/%d", current, total, c, d, wantCurrent, wantTotal)
	}
}

func confirm(t *testing.T, g *Gate) {
	t.Helper()
	if !g.PlaySucceeded(g.Revision()) {
		t.Fatal("起播确认被拒绝")
	}
}

// playingGate 设备已确认在播 A，位置为 current。
func playingGate(t *testing.T, current int) *Gate {
	t.Helper()
	g := newGate()
	g.SwitchTo(songA)
	confirm(t, g)
	expectSample(t, g, current, 300, current, 300)
	return g
}

func TestConsecutiveSwitchesIgnoreOldResults(t *testing.T) {
	g := playingGate(t, 1)
	g.SwitchTo(songB)
	old := g.Revision()
	g.SwitchTo(songC)
	if g.PlaySucceeded(old) {
		t.Error("旧的起播确认了新歌")
	}
	confirm(t, g)
	expectSample(t, g, 0, 180, 0, 180)
}

func TestSameSongUpdateKeepsPlayback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := playingGate(t, 240)
		g.SwitchTo(songB)
		confirm(t, g)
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
		expectSample(t, g, 240, 300, 240, 300)
	})
}

func TestHaltMasksUntilNextPlayback(t *testing.T) {
	g := playingGate(t, 60)
	g.Halt()
	expectSample(t, g, 61, 300, -1, -1)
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
	confirm(t, g)
	if g.Halted() {
		t.Error("重新起播后仍是停止状态")
	}
}

// 本机起播失败后，用户在播放器上直接恢复播放也算起播成功。
func TestResumeAfterFailedPlayback(t *testing.T) {
	g := playingGate(t, 240)
	g.SwitchTo(songB)
	g.PlayFailed(g.Revision())
	expectSample(t, g, 0, 180, -1, -1)
	g.ConfirmResume()
	expectSample(t, g, 1, 180, 1, 180)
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
	confirm(t, g)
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
