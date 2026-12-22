package cast

import "time"

// Timeline 当前播放的计时基准：设备回传校正位置，消息间隔内继续本地计时。
// 不含锁，由持有者保护。
type Timeline struct {
	position     *int
	total        *int
	playing      *bool
	measuredAt   time.Time
	confirmed    bool
	lastReported *int
	frozen       bool
}

func (t *Timeline) current() int {
	if t.position == nil {
		return 0
	}
	if t.frozen || t.playing != nil && !*t.playing {
		return *t.position
	}
	return *t.position + int(time.Since(t.measuredAt)/time.Second)
}

// Confirm 播放命令成功。回传可能先于响应到达，因此只补齐尚未收到的字段。
func (t *Timeline) Confirm(duration int) {
	if t.position == nil {
		t.position = new(0)
		t.measuredAt = time.Now()
	}
	if t.total == nil {
		t.total = &duration
	}
	if t.playing == nil {
		t.playing = new(true)
	}
	t.confirmed = true
	t.frozen = false
}

// Freeze 切歌等待期间停止本地累加，仍接受设备回传校正。
func (t *Timeline) Freeze() {
	t.Update(nil, nil)
	t.frozen = true
}

// Snapshot 播放命令成功后才有快照。
func (t *Timeline) Snapshot() (Snapshot, bool) {
	if !t.confirmed {
		return Snapshot{}, false
	}
	s := Snapshot{Progress: Progress{Current: t.current()}, Playing: true}
	if t.total != nil {
		s.Progress.Total = *t.total
	}
	if t.playing != nil {
		s.Playing = *t.playing
	}
	return s, true
}

// Update 写入新的位置和播放状态，nil 表示保持不变。
func (t *Timeline) Update(position *int, playing *bool) {
	now := t.current()
	if position != nil {
		now = *position
	}
	t.position = &now
	t.measuredAt = time.Now()
	if playing != nil {
		t.playing = new(*playing)
	}
}

// Report 接收设备回传。重复的位置表示没有新进度，继续沿用本地计时。
func (t *Timeline) Report(position, total *int, playing *bool) {
	if total != nil && *total > 0 {
		t.total = new(*total)
	}
	changed := position
	if position != nil {
		if t.lastReported != nil && *t.lastReported == *position {
			changed = nil
		}
		t.lastReported = new(*position)
	}
	if changed != nil || playing != nil && (t.playing == nil || *t.playing != *playing) {
		t.Update(changed, playing)
	}
}
