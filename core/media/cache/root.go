// Package cache 按块缓存当前歌曲的上游媒体，换歌时整份作废。
package cache

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
)

var root atomic.Pointer[string]

// SetRoot 设置并创建媒体缓存根目录，由宿主在启动时调用。
func SetRoot(dir string) error {
	dir = filepath.Join(dir, "ktv-media-cache")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	root.Store(&dir)
	return nil
}

// Root 返回媒体缓存根目录。Android 没有可用的系统临时目录，必须先调用 SetRoot。
func Root() (string, error) {
	if dir := root.Load(); dir != nil {
		return *dir, nil
	}
	if runtime.GOOS == "android" {
		return "", errors.New("媒体缓存目录尚未初始化")
	}
	return os.TempDir(), nil
}
