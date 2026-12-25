package output

import (
	"context"
	"sync/atomic"

	"github.com/egoist/mygo"

	"karamas/app/src-mygo/android"
)

// windows Android 的窗口：document 始终装着播放文档，外屏播放时它的页面移到外接屏，
// controller 在手机上显示控制界面。
type windows struct {
	document   *mygo.Window
	controller atomic.Pointer[mygo.Window]
}

// Capabilities 返回当前平台支持的播放位置，独立窗口只在桌面端可用。
func (o *Output) Capabilities() Capabilities {
	return Capabilities{Screen: true, Identify: true}
}

// OpenMain 打开主窗口，应用启动时调用一次。
func (o *Output) OpenMain() *mygo.Window {
	w := mygo.NewWindow(mygo.WindowOptions{Title: o.title, URL: "/", Page: pageOptions})
	o.document = w
	go func() {
		if err := android.EnableVideoFullscreen(context.Background()); err != nil {
			logger.Warnf("无法接管视频全屏：%v", err)
		}
	}()
	return w
}

// Focus 把独立的播放窗口带到最前。
func (o *Output) Focus() {}

func (o *Output) apply(ctx context.Context, target Target) error {
	if target.Kind == "embedded" {
		return o.attach(ctx)
	}
	if err := android.CoverPhone(ctx, target.Display.ID); err != nil {
		return err
	}
	defer func() {
		if err := android.UncoverPhone(context.WithoutCancel(ctx)); err != nil {
			logger.Warnf("无法收起投屏加载页：%v", err)
		}
	}()
	if o.controller.Load() == nil {
		controller, err := o.openController(ctx, mygo.WindowOptions{})
		if err != nil {
			return err
		}
		o.controller.Store(controller)
		// 控制界面先盖住播放文档，再把它的页面移到外接屏。
		controller.Show()
	}
	if err := android.PresentPlayback(ctx, target.Display.ID); err != nil {
		if err := o.attach(ctx); err != nil {
			logger.Warnf("恢复内嵌播放失败：%v", err)
		}
		return err
	}
	return nil
}

func (o *Output) attach(ctx context.Context) error {
	if err := android.ReturnPlayback(ctx); err != nil {
		return err
	}
	controller := o.controller.Swap(nil)
	if controller == nil {
		return nil
	}
	// 控制界面盖住布局恢复的过程，主窗口就位后才关闭。
	o.publish(View{Target: embedded, Switching: true})
	o.document.Show()
	controller.Destroy()
	return nil
}

// actual 返回画面当前的实际位置，切换失败后据此恢复界面。移到外接屏失败时画面已回到应用内；
// 目标屏幕已断开这类失败发生在移动之前，画面仍在原来的位置。
func (o *Output) actual(context.Context) Target {
	if o.controller.Load() == nil {
		return embedded
	}
	return o.Current().Target
}
