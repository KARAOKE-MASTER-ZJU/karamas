// Package output 管理主窗口和播放画面的位置：内嵌、独立窗口或指定屏幕。
package output

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"

	"karamas/core/log"
)

// readyTimeout 等待页面完成布局切换或加载的上限。
const readyTimeout = 20 * time.Second

var logger = log.New("APP")

// Target 播放位置，Display 和 Index 只在 Kind 为 screen 时有值。
type Target struct {
	// Kind embedded、window 或 screen。
	Kind    string   `json:"kind"`
	Display *Display `json:"display,omitempty"`
	Index   *int     `json:"index,omitempty"`
}

var embedded = Target{Kind: "embedded"}

// View 播放位置的完整快照，初始化查询和变更通知共用。
type View struct {
	Target    Target `json:"target"`
	Switching bool   `json:"switching"`
}

// Capabilities 平台支持的播放位置，Identify 表示能在屏幕上显示编号。
type Capabilities struct {
	Window   bool `json:"window"`
	Screen   bool `json:"screen"`
	Identify bool `json:"identify"`
}

var (
	changed          = mygo.NewEvent[View]("playback-output-changed")
	prepareRequested = mygo.NewEvent[uint64]("playback-output-prepare")
)

// 页面切后台后仍要接收遥控和歌单，也要能在用户点击之前出声。
var pageOptions = mygo.PageOptions{BackgroundThrottling: mygo.ThrottlingOff, Autoplay: mygo.AutoplayAllow}

// Output 播放画面所在的位置。
//
// 播放文档始终留在最初的主窗口里，切换位置时不重建播放器：独立播放时主窗口（Android 上是它的
// 页面）变成播放画面，控制界面在原位置另开窗口；返回内嵌时主窗口回到控制窗口的位置，控制窗口关闭。
type Output struct {
	windows
	title string

	// operation 串行切换操作。
	operation sync.Mutex

	mu       sync.Mutex
	view     View
	request  uint64
	prepared chan struct{}
	// controllerReady 控制界面首次绘制完成时关闭。
	controllerReady chan struct{}
}

// New 使用 title 作为窗口标题，窗口由 OpenMain 打开。
func New(title string) *Output {
	return &Output{title: title, view: View{Target: embedded}}
}

// Current 返回当前播放位置。
func (o *Output) Current() View {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.view
}

func (o *Output) publish(view View) {
	o.mu.Lock()
	o.view = view
	o.mu.Unlock()
	if err := changed.Broadcast(view); err != nil {
		logger.Errorf("广播播放输出状态失败：%v", err)
	}
}

func waitReady(ctx context.Context, ready <-chan struct{}) error {
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return errors.New("播放界面已关闭。")
	case <-time.After(readyTimeout):
		return errors.New("播放界面准备超时，请重试。")
	}
}

// prepare 让播放文档切到纯视频布局，并等它确认。
func (o *Output) prepare(ctx context.Context) error {
	ready := make(chan struct{})
	o.mu.Lock()
	o.request++
	request := o.request
	o.prepared = ready
	o.mu.Unlock()
	if err := prepareRequested.Emit(o.document, request); err != nil {
		return err
	}
	return waitReady(ctx, ready)
}

// Ready 确认播放文档已切到纯视频布局，request 是要求切换时的编号，过期的忽略。
func (o *Output) Ready(request uint64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.request == request && o.prepared != nil {
		close(o.prepared)
		o.prepared = nil
	}
}

// ControllerReady 确认控制界面已可显示。
func (o *Output) ControllerReady() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.controllerReady != nil {
		close(o.controllerReady)
		o.controllerReady = nil
	}
}

// keepTitle 窗口标题由外壳决定，不随页面标题变化。
func keepTitle(w *mygo.Window) {
	w.Page().OnPageTitleUpdated(func(e *mygo.TitleEvent) { e.PreventDefault() })
}

// openController 在后台打开控制界面，等它和播放文档都准备好后返回；失败时控制界面已关闭。
func (o *Output) openController(ctx context.Context, options mygo.WindowOptions) (*mygo.Window, error) {
	// 准备期间主窗口被关闭就不再等待，否则隐藏的控制界面会让应用继续运行。
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer o.document.OnClosed(cancel)()
	ready := make(chan struct{})
	o.mu.Lock()
	o.controllerReady = ready
	o.mu.Unlock()
	options.Title, options.URL, options.Hidden, options.Page = o.title, "/?playback-controller", true, pageOptions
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

// Set 切换播放位置：embedded、window 或屏幕列表中的标识。
func (o *Output) Set(ctx context.Context, output string) error {
	capabilities := o.Capabilities()
	screen := strings.HasPrefix(output, "screen:")
	switch {
	case output != "embedded" && output != "window" && !screen:
		return errors.New("播放位置无效。")
	case output == "window" && !capabilities.Window, screen && !capabilities.Screen:
		return errors.New("当前平台不支持所选播放位置。")
	}
	o.operation.Lock()
	defer o.operation.Unlock()
	view := o.Current()
	view.Switching = true
	o.publish(view)
	target, err := o.move(ctx, output, screen)
	if err != nil {
		target = o.actual(ctx)
	}
	o.publish(View{Target: target})
	return err
}

func (o *Output) move(ctx context.Context, output string, screen bool) (Target, error) {
	target := Target{Kind: output}
	if screen {
		displays, err := Displays(ctx)
		if err != nil {
			return target, err
		}
		found := false
		for i, display := range displays {
			if display.ID == output {
				target, found = Target{Kind: "screen", Display: &display, Index: &i}, true
			}
		}
		if !found {
			return target, errDisplayUnavailable
		}
	}
	return target, o.apply(ctx, target)
}
