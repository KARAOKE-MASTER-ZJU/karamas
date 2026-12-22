package output

import "errors"

// Display 可用于播放的屏幕，宽高为物理像素。
type Display struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	// BuiltIn 系统没有给出时为 null。
	BuiltIn *bool `json:"builtIn"`
}

var errDisplayUnavailable = errors.New("所选屏幕已变化，请刷新屏幕列表。")
