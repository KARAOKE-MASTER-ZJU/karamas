package main

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
)

const (
	playbackTitle = appName + " · 播放窗口"
	// outputReadyTimeout 等待页面完成布局切换或加载的上限。
	outputReadyTimeout = 20 * time.Second
)

// outputTarget 播放位置，Display 和 Index 只在 Kind 为 screen 时有值。
type outputTarget struct {
	// Kind embedded、window 或 screen。
	Kind    string           `json:"kind"`
	Display *playbackDisplay `json:"display,omitempty"`
	Index   *int             `json:"index,omitempty"`
}

var embedded = outputTarget{Kind: "embedded"}

// outputView 播放位置的完整快照，初始化查询和变更通知共用。
type outputView struct {
	Target    outputTarget `json:"target"`
	Switching bool         `json:"switching"`
}

type outputCapabilities struct {
	Window   bool `json:"window"`
	Screen   bool `json:"screen"`
	Identify bool `json:"identify"`
}

var (
	outputChanged = mygo.NewEvent[outputView]("playback-output-changed")
	outputPrepare = mygo.NewEvent[uint64]("playback-output-prepare")
)

// 页面切后台后仍要接收遥控和歌单，也要能在用户点击之前出声。
var pageOptions = mygo.PageOptions{BackgroundThrottling: mygo.ThrottlingOff, Autoplay: mygo.AutoplayAllow}

// playbackOutput 管理播放画面所在的位置。
//
// 播放文档始终留在最初的主窗口里，切换位置时不重建播放器：独立播放时主窗口（Android 上是它的
// 页面）变成播放画面，控制界面在原位置另开窗口；返回内嵌时主窗口回到控制窗口的位置，控制窗口关闭。
type playbackOutput struct {
	outputWindows

	// operation 串行切换操作。
	operation sync.Mutex

	mu       sync.Mutex
	view     outputView
	request  uint64
	prepared chan struct{}
	// controllerReady 控制界面首次绘制完成时关闭。
	controllerReady chan struct{}
}

func newPlaybackOutput() *playbackOutput {
	return &playbackOutput{view: outputView{Target: embedded}}
}

func (o *playbackOutput) current() outputView {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.view
}

func (o *playbackOutput) publish(view outputView) {
	o.mu.Lock()
	o.view = view
	o.mu.Unlock()
	if err := outputChanged.Broadcast(view); err != nil {
		logger.Errorf("广播播放输出状态失败：%v", err)
	}
}

func waitReady(ctx context.Context, ready <-chan struct{}) error {
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return failure("WINDOW_CLOSED", "播放界面已关闭。")
	case <-time.After(outputReadyTimeout):
		return failure("WINDOW_TIMEOUT", "播放界面准备超时，请重试。")
	}
}

// prepare 让播放文档切到纯视频布局，并等它确认。
func (o *playbackOutput) prepare(ctx context.Context) error {
	ready := make(chan struct{})
	o.mu.Lock()
	o.request++
	request := o.request
	o.prepared = ready
	o.mu.Unlock()
	if err := outputPrepare.Emit(o.document, request); err != nil {
		return failure("PLAYBACK_WINDOW", err.Error())
	}
	return waitReady(ctx, ready)
}

// keepTitle 窗口标题由外壳决定，不随页面标题变化。
func keepTitle(w *mygo.Window) {
	w.Page().OnPageTitleUpdated(func(e *mygo.TitleEvent) { e.PreventDefault() })
}

// openController 在后台打开控制界面，等它和播放文档都准备好后返回；失败时控制界面已关闭。
func (o *playbackOutput) openController(ctx context.Context, options mygo.WindowOptions) (*mygo.Window, error) {
	// 准备期间主窗口被关闭就不再等待，否则隐藏的控制界面会让应用继续运行。
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer o.document.OnClosed(cancel)()
	ready := make(chan struct{})
	o.mu.Lock()
	o.controllerReady = ready
	o.mu.Unlock()
	options.Title, options.URL, options.Hidden, options.Page = appName, "/?playback-controller", true, pageOptions
	controller := mygo.NewWindow(options)
	keepTitle(controller)
	err := waitReady(ctx, ready)
	if err == nil {
		err = o.prepare(ctx)
	}
	if err != nil {
		controller.Destroy()
		return nil, err
	}
	return controller, nil
}

func (o *playbackOutput) set(ctx context.Context, output string) error {
	capabilities := o.capabilities()
	screen := strings.HasPrefix(output, "screen:")
	switch {
	case output != "embedded" && output != "window" && !screen:
		return failure("WINDOW_OUTPUT", "播放位置无效。")
	case output == "window" && !capabilities.Window, screen && !capabilities.Screen:
		return failure("WINDOW_UNSUPPORTED", "当前平台不支持所选播放位置。")
	}
	o.operation.Lock()
	defer o.operation.Unlock()
	view := o.current()
	view.Switching = true
	o.publish(view)
	target, err := o.move(ctx, output, screen)
	if err != nil {
		target = o.actual(ctx)
	}
	o.publish(outputView{Target: target})
	return err
}

func (o *playbackOutput) move(ctx context.Context, output string, screen bool) (outputTarget, error) {
	target := outputTarget{Kind: output}
	if screen {
		displays, err := listDisplays(ctx)
		if err != nil {
			return target, err
		}
		found := false
		for i, display := range displays {
			if display.ID == output {
				target, found = outputTarget{Kind: "screen", Display: &display, Index: &i}, true
			}
		}
		if !found {
			return target, errDisplayUnavailable
		}
	}
	return target, o.apply(ctx, target)
}

// GetPlaybackOutputCapabilities 返回当前平台支持的播放位置。
func (a *App) GetPlaybackOutputCapabilities() outputCapabilities { return a.output.capabilities() }

// GetPlaybackOutput 返回当前播放位置。
func (a *App) GetPlaybackOutput() outputView { return a.output.current() }

// SetPlaybackOutput 切换播放位置：embedded、window 或屏幕列表中的标识。
func (a *App) SetPlaybackOutput(ctx context.Context, args struct {
	Output string `json:"output"`
}) error {
	// 返回内嵌时发起调用的控制窗口会关闭，切换仍要执行完。
	return a.output.set(context.WithoutCancel(ctx), args.Output)
}

// FocusPlaybackOutput 把播放窗口带到最前。
func (a *App) FocusPlaybackOutput() { a.output.focus() }

// PlaybackOutputReady 播放文档已切到纯视频布局。
func (a *App) PlaybackOutputReady(args struct {
	RequestID uint64 `json:"requestId"`
}) {
	o := a.output
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.request == args.RequestID && o.prepared != nil {
		close(o.prepared)
		o.prepared = nil
	}
}

// PlaybackControllerReady 控制界面已可显示。
func (a *App) PlaybackControllerReady() {
	o := a.output
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.controllerReady != nil {
		close(o.controllerReady)
		o.controllerReady = nil
	}
}

// ListPlaybackDisplays 枚举可用屏幕。
func (a *App) ListPlaybackDisplays(ctx context.Context) ([]playbackDisplay, error) {
	return listDisplays(ctx)
}

// IdentifyPlaybackDisplays 在每块屏幕上短暂显示编号。
func (a *App) IdentifyPlaybackDisplays(ctx context.Context, args struct {
	DisplayIDs []string `json:"displayIds"`
}) error {
	return identifyDisplays(ctx, args.DisplayIDs)
}
