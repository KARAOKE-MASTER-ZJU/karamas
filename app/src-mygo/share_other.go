//go:build !darwin

package main

import "github.com/egoist/mygo"

// shareFile 弹出系统分享面板，桌面平台返回不支持。
func shareFile(_ *mygo.Window, path string, x, y float64) error {
	return mygo.Share(mygo.ShareOptions{Files: []string{path}, X: x, Y: y})
}
