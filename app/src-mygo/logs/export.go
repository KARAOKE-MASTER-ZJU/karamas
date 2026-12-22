package logs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"karamas/core/log"
)

const (
	exportPrefix = "karamas-logs-"
	exportMaxAge = 24 * time.Hour
)

// exportText 优先导出文件里的历史记录，没有文件时使用内存中的日志。
func (b *Buffer) exportText() (string, error) {
	if b.directory != "" {
		text, err := readHistory(b.directory)
		if err != nil && !os.IsNotExist(err) {
			return "", err
		}
		if text != "" {
			return text, nil
		}
	}
	var text strings.Builder
	for _, entry := range b.Snapshot(log.Trace, "", 0).Entries {
		text.WriteString(formatRecord(log.Record{
			Time: time.UnixMilli(entry.Time), Level: entry.level, Target: entry.Target, Message: entry.Message,
		}))
	}
	if text.Len() == 0 {
		return "", errors.New("暂无可导出的日志")
	}
	return text.String(), nil
}

// Export 把日志写成 directory 里的一个文本文件，返回它的路径。
func (b *Buffer) Export(directory string) (string, error) {
	b.Flush()
	text, err := b.exportText()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return "", err
	}
	removeOldExports(directory)
	path := filepath.Join(directory, exportPrefix+time.Now().Format("20060102-150405.000")+".txt")
	return path, os.WriteFile(path, []byte(text), 0o644)
}

// removeOldExports 清理一天前的导出文件；接收方可能稍后才读取，不能立即删除。
func removeOldExports(directory string) {
	paths, _ := filepath.Glob(filepath.Join(directory, exportPrefix+"*.txt"))
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) > exportMaxAge {
			os.Remove(path)
		}
	}
}
