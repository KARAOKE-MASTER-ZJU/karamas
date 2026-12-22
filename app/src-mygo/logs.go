package main

import (
	"context"
	"path/filepath"
	"runtime"

	"github.com/egoist/mygo"

	"karamas/app/src-mygo/logs"
	"karamas/core/log"
)

// parseLevel 解析页面使用的级别名称。
func parseLevel(name string) (log.Level, error) {
	level, err := logs.ParseLevel(name)
	return level, withCode("INVALID_ARGUMENT", err)
}

type levelArgs struct {
	Level string `json:"level"`
}

// SetLogLevel 设置后续日志的记录级别。
func (a *App) SetLogLevel(args levelArgs) error {
	level, err := parseLevel(args.Level)
	if err == nil {
		log.SetLevel(level)
	}
	return err
}

// WriteLog 页面日志使用相同的级别和留存规则。
func (a *App) WriteLog(args struct {
	Level   string `json:"level"`
	Message string `json:"message"`
}) error {
	level, err := parseLevel(args.Level)
	if err == nil {
		log.Write(level, "frontend", args.Message)
	}
	return err
}

// GetLogs 按展示条件读取留存日志，不改变记录级别。
func (a *App) GetLogs(args struct {
	Level string `json:"level"`
	Query string `json:"query"`
	Limit *int   `json:"limit"`
}) (logs.Snapshot, error) {
	level, err := parseLevel(args.Level)
	if err != nil {
		return logs.Snapshot{}, err
	}
	limit := 0
	if args.Limit != nil {
		limit = *args.Limit
	}
	return a.records.Snapshot(level, args.Query, limit), nil
}

// ClearLogs 清空留存日志，并通知正在查看的页面。
func (a *App) ClearLogs() error { return a.records.Clear() }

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
	path, err := a.records.Export(filepath.Join(a.directories.cache, "log-exports"))
	if err != nil {
		return false, withCode("LOG_EXPORT", err)
	}
	window := mygo.CallerWindow(ctx)
	if !share {
		return saveExport(window, path)
	}
	var x, y float64
	if args.Position != nil {
		x, y = args.Position.X, args.Position.Y
	}
	return true, withCode("LOG_SHARE", shareFile(window, path, x, y))
}
