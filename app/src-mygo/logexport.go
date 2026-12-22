package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/egoist/mygo"

	"karamas/core/log"
)

const (
	exportPrefix = "karamas-logs-"
	exportMaxAge = 24 * time.Hour
)

// exportText 优先导出文件里的历史记录，没有文件时使用内存中的日志。
func (b *logBuffer) exportText() (string, error) {
	if b.directory != "" {
		text, err := readLogHistory(b.directory)
		if err != nil && !os.IsNotExist(err) {
			return "", failure("LOG_EXPORT", err.Error())
		}
		if text != "" {
			return text, nil
		}
	}
	var text strings.Builder
	for _, entry := range b.snapshot(log.Trace, "", 0).Entries {
		text.WriteString(formatRecord(log.Record{
			Time: time.UnixMilli(entry.Time), Level: entry.level, Target: entry.Target, Message: entry.Message,
		}))
	}
	if text.Len() == 0 {
		return "", failure("NO_LOGS", "暂无可导出的日志")
	}
	return text.String(), nil
}

// CanShareLogs 报告当前平台是否提供系统分享。
func (a *App) CanShareLogs() bool {
	return runtime.GOOS == "darwin" || runtime.GOOS == "android"
}

// ExportLogs 保存或分享日志，用户取消时返回 false。
func (a *App) ExportLogs(ctx context.Context, args struct {
	// Action save 或 share。
	Action string `json:"action"`
	// Position 分享面板指向的位置，相对页面左上角。
	Position *struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	} `json:"position"`
}) (bool, error) {
	share := args.Action != "save"
	if share && !a.CanShareLogs() {
		return false, failure("UNSUPPORTED_PLATFORM", "当前平台不支持系统分享，请使用保存日志")
	}
	a.records.flush()
	text, err := a.records.exportText()
	if err != nil {
		return false, err
	}
	name := exportPrefix + time.Now().Format("20060102-150405.000") + ".txt"
	path, err := writeExport(filepath.Join(a.directories.cache, "log-exports"), name, text)
	if err != nil {
		return false, failure("LOG_EXPORT", err.Error())
	}
	window := mygo.CallerWindow(ctx)
	if !share {
		return saveExport(window, path, name)
	}
	var x, y float64
	if args.Position != nil {
		x, y = args.Position.X, args.Position.Y
	}
	return true, withCode("LOG_SHARE", shareFile(window, path, x, y))
}

func writeExport(directory, name, text string) (string, error) {
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return "", err
	}
	removeOldExports(directory)
	path := filepath.Join(directory, name)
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
