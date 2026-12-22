package cast

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func snapshot(t *testing.T, line *Timeline) Snapshot {
	t.Helper()
	s, ok := line.Snapshot()
	if !ok {
		t.Fatal("没有播放快照")
	}
	return s
}

// 重复的回传位置不能让进度停住，暂停和冻结期间不能继续累加。
func TestTimelineKeepsCountingBetweenReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var line Timeline
		if _, ok := line.Snapshot(); ok {
			t.Fatal("播放命令成功前不应有快照")
		}
		line.Report(new(5), new(200), nil)
		line.Confirm(180)
		time.Sleep(3 * time.Second)
		if s := snapshot(t, &line); s.Progress != (Progress{8, 200}) || !s.Playing {
			t.Fatalf("回传先到时应保留：%+v", s)
		}
		line.Report(new(5), nil, nil)
		if s := snapshot(t, &line); s.Progress.Current != 8 {
			t.Fatalf("重复位置不应回退：%+v", s)
		}
		line.Report(new(20), nil, new(false))
		time.Sleep(3 * time.Second)
		if s := snapshot(t, &line); s.Progress.Current != 20 || s.Playing {
			t.Fatalf("暂停后不应累加：%+v", s)
		}
		line.Update(nil, new(true))
		time.Sleep(2 * time.Second)
		line.Freeze()
		time.Sleep(2 * time.Second)
		if s := snapshot(t, &line); s.Progress.Current != 22 {
			t.Fatalf("冻结后不应累加：%+v", s)
		}
	})
}

func TestOnlyTimeoutsAreRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		got, err := RetryRequest(t.Context(), "测试请求", func(context.Context) (int, error) {
			if calls++; calls == 1 {
				return 0, context.DeadlineExceeded
			}
			return 7, nil
		})
		if got != 7 || err != nil || calls != 2 {
			t.Fatalf("got = %d, err = %v, calls = %d", got, err, calls)
		}
		calls = 0
		refused := errors.New("设备拒绝")
		if _, err := RetryRequest(t.Context(), "测试请求", func(context.Context) (int, error) {
			calls++
			return 0, refused
		}); err != refused || calls != 1 {
			t.Fatalf("err = %v, calls = %d", err, calls)
		}
	})
}
