//go:build !android && !ios

package main

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
)

const (
	mainWidth, mainHeight         = 960, 640
	playbackWidth, playbackHeight = 960, 540
	// fullScreenTimeout 等待系统完成全屏切换动画的上限。
	fullScreenTimeout = 5 * time.Second
)

// outputWindows 桌面端的窗口：document 始终装着播放文档，controller 只在独立播放时存在。
type outputWindows struct {
	document   *mygo.Window
	controller atomic.Pointer[mygo.Window]
}

func (o *playbackOutput) capabilities() outputCapabilities {
	return outputCapabilities{Window: true, Screen: true, Identify: true}
}

func (o *playbackOutput) openMain(startup *startupTimer) {
	w := mygo.NewWindow(mygo.WindowOptions{
		Title: appName, URL: "/", Width: mainWidth, Height: mainHeight, UseContentSize: true, Page: pageOptions,
	})
	keepTitle(w)
	startup.watch(w.Page())
	o.document = w
	w.OnClose(func(e *mygo.CloseEvent) {
		// 独立播放时关闭播放窗口是回到主界面，不退出应用。
		if o.controller.Load() == nil || e.Quitting {
			return
		}
		e.PreventDefault()
		go func() {
			if err := o.set(context.Background(), "embedded"); err != nil {
				logger.Errorf("返回内嵌播放失败：%v", err)
			}
		}()
	})
	w.OnLeaveFullScreen(func() {
		// 用户自行退出全屏后，画面仍在独立窗口里。
		if view := o.current(); view.Target.Kind == "screen" && !view.Switching {
			o.publish(outputView{Target: outputTarget{Kind: "window"}})
		}
	})
}

func (o *playbackOutput) focus() {
	if o.controller.Load() == nil {
		return
	}
	o.document.Restore()
	o.document.Show()
	o.document.Focus()
}

// placement 窗口的位置和显示状态，用于在主界面和播放窗口之间交接。
type placement struct {
	bounds                mygo.Rectangle
	maximized, fullScreen bool
}

// take 读取窗口位置，先退出全屏和最大化以取得还原后的边界。
func take(w *mygo.Window) (placement, error) {
	p := placement{maximized: w.IsMaximized(), fullScreen: w.IsFullScreen()}
	if err := setFullScreen(w, false); err != nil {
		return p, err
	}
	if w.IsMaximized() {
		w.Unmaximize()
	}
	p.bounds = w.Bounds()
	return p, nil
}

func place(w *mygo.Window, p placement) error {
	if w.IsMaximized() {
		w.Unmaximize()
	}
	w.SetBounds(p.bounds)
	if p.maximized {
		w.Maximize()
	}
	return setFullScreen(w, p.fullScreen)
}

// setFullScreen 切换全屏并等系统完成，动画期间调整窗口会被忽略。
func setFullScreen(w *mygo.Window, enter bool) error {
	if w.IsFullScreen() == enter {
		return nil
	}
	done := make(chan struct{}, 1)
	notify := func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	if enter {
		defer w.OnEnterFullScreen(notify)()
	} else {
		defer w.OnLeaveFullScreen(notify)()
	}
	w.SetFullScreen(enter)
	select {
	case <-done:
		return nil
	case <-time.After(fullScreenTimeout):
	}
	switch {
	case w.IsFullScreen() == enter:
		return nil
	case enter:
		return failure("PLAYBACK_WINDOW", "未能在所选屏幕全屏播放，请重试。")
	default:
		return failure("PLAYBACK_WINDOW", "播放窗口未能退出全屏，请重试。")
	}
}

func (o *playbackOutput) apply(ctx context.Context, target outputTarget) error {
	if target.Kind == "embedded" {
		return o.attach()
	}
	var display *mygo.Display
	if target.Kind == "screen" {
		found, ok := displayByID(target.Display.ID)
		if !ok {
			return errDisplayUnavailable
		}
		display = &found
	}
	if o.controller.Load() == nil {
		if err := o.detach(ctx); err != nil {
			return err
		}
	}
	w := o.document
	w.Restore()
	if display == nil || !o.fullScreenOn(*display) {
		if err := setFullScreen(w, false); err != nil {
			return err
		}
		if display != nil {
			w.SetPosition(display.Bounds.X, display.Bounds.Y)
		}
		w.Show()
		if display != nil {
			if err := setFullScreen(w, true); err != nil {
				return err
			}
			if !o.fullScreenOn(*display) {
				return failure("PLAYBACK_WINDOW", "未能在所选屏幕全屏播放，请重试。")
			}
		}
	}
	w.Focus()
	return nil
}

func (o *playbackOutput) fullScreenOn(display mygo.Display) bool {
	return o.document.IsFullScreen() && mygo.Screen.DisplayMatching(o.document.Bounds()).ID == display.ID
}

// detach 把主窗口变成播放窗口，控制界面在原位置另开。
func (o *playbackOutput) detach(ctx context.Context) error {
	w := o.document
	origin, err := take(w)
	if err != nil {
		return err
	}
	controller, err := o.openController(ctx, mygo.WindowOptions{
		Position: &mygo.Point{X: origin.bounds.X, Y: origin.bounds.Y},
		Width:    origin.bounds.Width, Height: origin.bounds.Height,
	})
	if err != nil {
		if err := place(w, origin); err != nil {
			logger.Warnf("恢复主窗口失败：%v", err)
		}
		return err
	}
	o.controller.Store(controller)
	controller.OnClosed(func() {
		// 用户关闭控制界面就是退出应用，播放窗口不单独留下。
		if o.controller.CompareAndSwap(controller, nil) {
			w.Destroy()
		}
	})
	// 控制界面先盖住原位置，主窗口再移开。
	controller.Show()
	w.SetTitle(playbackTitle)
	w.SetMinimumSize(320, 180)
	area := mygo.Screen.DisplayMatching(origin.bounds).WorkArea
	w.SetContentSize(playbackWidth, playbackHeight)
	width, height := w.Size()
	width, height = min(width, area.Width), min(height, area.Height)
	w.SetBounds(mygo.Rectangle{
		X: area.X + (area.Width-width)/2, Y: area.Y + (area.Height-height)/2, Width: width, Height: height,
	})
	o.publish(outputView{Target: outputTarget{Kind: "window"}, Switching: true})
	if origin.maximized {
		controller.Maximize()
	}
	if origin.fullScreen {
		if err := setFullScreen(controller, true); err != nil {
			logger.Warnf("控制界面未能恢复全屏：%v", err)
		}
	}
	return nil
}

// attach 让主窗口回到控制界面的位置，再关闭控制界面。
func (o *playbackOutput) attach() error {
	w := o.document
	controller := o.controller.Load()
	if controller == nil {
		w.Restore()
		w.Focus()
		return nil
	}
	if err := setFullScreen(w, false); err != nil {
		return err
	}
	controller.Restore()
	origin, err := take(controller)
	if err != nil {
		return err
	}
	w.Restore()
	w.SetMinimumSize(0, 0)
	w.SetTitle(appName)
	if err := place(w, origin); err != nil {
		logger.Warnf("恢复主窗口失败：%v", err)
	}
	// 控制界面盖住布局恢复的过程，主窗口就位后才关闭。
	o.publish(outputView{Target: embedded, Switching: true})
	w.Show()
	w.Focus()
	o.controller.Store(nil)
	controller.Destroy()
	return nil
}

// actual 返回画面当前的实际位置，切换失败后据此恢复界面。
func (o *playbackOutput) actual(ctx context.Context) outputTarget {
	if o.controller.Load() == nil {
		return embedded
	}
	if o.document.IsFullScreen() {
		displays, _ := listDisplays(ctx)
		id := displayID(mygo.Screen.DisplayMatching(o.document.Bounds()))
		for i, display := range displays {
			if display.ID == id {
				return outputTarget{Kind: "screen", Display: &display, Index: &i}
			}
		}
	}
	return outputTarget{Kind: "window"}
}
