package main

import (
	"context"
	"sync/atomic"

	"github.com/egoist/mygo"

	"karamas/app/src-mygo/android"
)

// outputWindows Android 的窗口：document 始终装着播放文档，外屏播放时它的页面移到外接屏，
// controller 在手机上显示控制界面。
type outputWindows struct {
	document   *mygo.Window
	controller atomic.Pointer[mygo.Window]
}

// 窗口输出只在桌面端可用。
func (o *playbackOutput) capabilities() outputCapabilities {
	return outputCapabilities{Screen: true, Identify: true}
}

func (o *playbackOutput) openMain(startup *startupTimer) {
	w := mygo.NewWindow(mygo.WindowOptions{Title: appName, URL: "/", Page: pageOptions})
	startup.watch(w.Page())
	o.document = w
	go func() {
		if err := android.EnableVideoFullscreen(context.Background()); err != nil {
			logger.Warnf("无法接管视频全屏：%v", err)
		}
	}()
}

func (o *playbackOutput) focus() {}

func (o *playbackOutput) apply(ctx context.Context, target outputTarget) error {
	if target.Kind == "embedded" {
		return o.attach(ctx)
	}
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
		return failure("ANDROID_PRESENTATION", err.Error())
	}
	return nil
}

func (o *playbackOutput) attach(ctx context.Context) error {
	if err := android.ReturnPlayback(ctx); err != nil {
		return failure("ANDROID_PRESENTATION", err.Error())
	}
	controller := o.controller.Swap(nil)
	if controller == nil {
		return nil
	}
	// 控制界面盖住布局恢复的过程，主窗口就位后才关闭。
	o.publish(outputView{Target: embedded, Switching: true})
	o.document.Show()
	controller.Destroy()
	return nil
}

// actual 返回画面当前的实际位置，切换失败后据此恢复界面。移到外接屏失败时画面已回到应用内；
// 目标屏幕已断开这类失败发生在移动之前，画面仍在原来的位置。
func (o *playbackOutput) actual(context.Context) outputTarget {
	if o.controller.Load() == nil {
		return embedded
	}
	return o.current().Target
}
