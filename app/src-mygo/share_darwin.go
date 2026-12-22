package main

import (
	"github.com/ebitengine/purego/objc"
	"github.com/egoist/mygo"
)

// shareFile 在页面的指定位置弹出系统分享菜单。
//
// TODO(mygo): MyGO 1.0.0-beta.14 只在手机上提供 Share，正式支持桌面后改用 Window.Share。
func shareFile(window *mygo.Window, path string, x, y float64) error {
	type rect struct{ X, Y, Width, Height float64 }
	const edgeMinY = 1
	mygo.RunOnMain(func() {
		view := objc.ID(window.Page().NativeHandle())
		if view == 0 {
			return
		}
		class := func(name string) objc.ID { return objc.ID(objc.GetClass(name)) }
		send := func(target objc.ID, selector string, args ...any) objc.ID {
			return target.Send(objc.RegisterName(selector), args...)
		}
		text := send(class("NSString"), "stringWithUTF8String:", path+"\x00")
		items := send(class("NSArray"), "arrayWithObject:", send(class("NSURL"), "fileURLWithPath:", text))
		picker := send(send(class("NSSharingServicePicker"), "alloc"), "initWithItems:", items)
		send(picker, "showRelativeToRect:ofView:preferredEdge:", rect{x, y, 1, 1}, view, uint(edgeMinY))
		send(picker, "autorelease")
	})
	return nil
}
