package main

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
)

// startupStall 超过这个时间界面仍未挂载时，记录已到达和未到达的阶段。
const startupStall = 15 * time.Second

// 主页面的启动阶段。script、output 和 mounted 由页面上报。
var startupStages = []struct{ id, name string }{
	{"ready", "窗口创建"},
	{"pageStarted", "页面开始加载"},
	{"pageFinished", "页面加载完成"},
	{"script", "前端脚本执行"},
	{"output", "播放输出就绪"},
	{"mounted", "界面挂载"},
}

// startupTimer 记录主页面各启动阶段的耗时，定位启动时的黑屏或白屏卡在哪一步。
type startupTimer struct {
	started time.Time
	// before 进程创建到 Go 入口的时间，只有 Android 能取得。
	before time.Duration

	mu       sync.Mutex
	stages   map[string]time.Duration
	finished bool
}

func newStartupTimer() *startupTimer {
	return &startupTimer{started: time.Now(), before: processAge(), stages: map[string]time.Duration{}}
}

func (t *startupTimer) ready() {
	t.mark("ready", time.Now())
	time.AfterFunc(startupStall, t.reportStall)
}

func (t *startupTimer) watch(page *mygo.Page) {
	page.OnDidNavigate(func(string) { t.mark("pageStarted", time.Now()) })
	page.OnDidFinishLoad(func() { t.mark("pageFinished", time.Now()) })
}

// mark 每个阶段只记第一次；界面挂载后写一行汇总，之后的上报忽略。
func (t *startupTimer) mark(stage string, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, seen := t.stages[stage]; seen || t.finished {
		return
	}
	t.stages[stage] = max(at.Sub(t.started), 0)
	if stage == "mounted" {
		t.finished = true
		logger.Infof("启动耗时：%s", t.summary())
	}
}

func (t *startupTimer) reportStall() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.finished {
		return
	}
	var missing []string
	for _, stage := range startupStages {
		if _, seen := t.stages[stage.id]; !seen {
			missing = append(missing, stage.name)
		}
	}
	logger.Warnf("启动 %d 秒后界面仍未挂载：%s；未到达：%s",
		int(startupStall.Seconds()), t.summary(), strings.Join(missing, "、"))
}

func (t *startupTimer) summary() string {
	type reached struct {
		name    string
		elapsed time.Duration
	}
	var stages []reached
	for _, stage := range startupStages {
		if elapsed, ok := t.stages[stage.id]; ok {
			stages = append(stages, reached{stage.name, elapsed})
		}
	}
	slices.SortStableFunc(stages, func(a, b reached) int { return int(a.elapsed - b.elapsed) })
	if t.before > 0 {
		stages = append([]reached{{"进程启动到 Go 入口", t.before}}, stages...)
	}
	parts := make([]string, len(stages))
	for i, stage := range stages {
		parts[i] = stage.name + " " + seconds(stage.elapsed)
	}
	if len(parts) == 0 {
		return "无"
	}
	return strings.Join(parts, "，")
}

// ReportStartupStage 记录页面启动阶段，At 为 Unix 毫秒时间戳。
func (a *App) ReportStartupStage(args struct {
	Stage string  `json:"stage"`
	At    float64 `json:"at"`
}) {
	switch args.Stage {
	case "script", "output", "mounted":
		a.startup.mark(args.Stage, time.UnixMilli(int64(args.At)))
	}
}

func seconds(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'f', 2, 64) + "s" }
