package main

import (
	"fmt"
	stdlog "log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"

	"karamas/core/log"
)

const (
	logCapacity = 10_000
	// logNotifyInterval 合并短时间内的多条日志，避免页面反复读取。
	logNotifyInterval = 100 * time.Millisecond
)

// logsChanged 通知查看页面重新读取日志，记录本身保存在外壳。
var logsChanged = mygo.NewEvent[struct{}]("casting://logs-changed")

type logEntry struct {
	ID uint64 `json:"id"`
	// Time Unix 毫秒时间戳。
	Time    int64  `json:"time"`
	Level   string `json:"level"`
	Target  string `json:"target"`
	Message string `json:"message"`

	level log.Level
}

type logSnapshot struct {
	Entries  []logEntry `json:"entries"`
	Total    int        `json:"total"`
	Retained int        `json:"retained"`
}

// levelName 页面使用的级别名称。
func levelName(level log.Level) string {
	if level == log.Warn {
		return "warning"
	}
	return level.String()
}

func parseLevel(name string) (log.Level, error) {
	if name == "warning" {
		return log.Warn, nil
	}
	level, ok := log.ParseLevel(name)
	if !ok || level == log.Off {
		return log.Off, failure("INVALID_ARGUMENT", "未知的日志级别")
	}
	return level, nil
}

// logBuffer 保留最近的日志，与页面生命周期无关，并同时写入文件。
type logBuffer struct {
	directory string
	files     *logFiles

	mu       sync.Mutex
	capacity int
	entries  []logEntry
	nextID   uint64
	notify   *time.Timer
}

func newLogBuffer(capacity int) *logBuffer { return &logBuffer{capacity: capacity} }

// startLogging 接管核心日志，默认记录 info 及更严重的日志。文件不可用时只保留在内存。
func startLogging(directory string) *logBuffer {
	b := newLogBuffer(logCapacity)
	files, err := openLogFiles(directory, maxLogSize, maxLogArchives)
	if err == nil {
		b.files, b.directory = files, directory
		err = recordCrashes(filepath.Join(directory, crashFile))
	}
	log.SetSink(b.write)
	stdlog.SetFlags(0)
	stdlog.SetOutput(standardLog{})
	if err != nil {
		logger.Warnf("文件日志初始化失败，当前记录仅保留在内存：%v", err)
	}
	logger.Infof("应用启动：karamas v%s (%s)", mygo.App.Version(), runtime.GOOS)
	return b
}

// crashSeparator 每条崩溃记录的结尾，与已发布版本一致。
const crashSeparator = "----\n"

// recordCrashes 让运行时在进程崩溃退出前写下 panic 和出错协程的调用栈。
func recordCrashes(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := stampCrash(file); err != nil {
		return err
	}
	return debug.SetCrashOutput(file, debug.CrashOptions{})
}

// stampCrash 给上次的崩溃记录补上时间。运行时写下的内容不带时间，以文件修改时间为准。
func stampCrash(file *os.File) error {
	info, err := file.Stat()
	if err != nil || info.Size() == 0 {
		return err
	}
	end := make([]byte, min(info.Size(), int64(len(crashSeparator))))
	if _, err := file.ReadAt(end, info.Size()-int64(len(end))); err != nil {
		return err
	}
	if string(end) == crashSeparator {
		return nil
	}
	_, err = fmt.Fprintf(file, "崩溃时间：%s\n%s", info.ModTime().Format(logTimeFormat), crashSeparator)
	return err
}

// standardLog 收下 MyGO 和标准库写到标准日志的内容。
type standardLog struct{}

func (standardLog) Write(p []byte) (int, error) {
	log.Write(log.Warn, "MYGO", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func (b *logBuffer) write(r log.Record) {
	b.mu.Lock()
	b.nextID++
	if len(b.entries) == b.capacity {
		b.entries = b.entries[1:]
	}
	b.entries = append(b.entries, logEntry{b.nextID, r.Time.UnixMilli(), levelName(r.Level), r.Target, r.Message, r.Level})
	if b.notify == nil {
		b.notify = time.AfterFunc(logNotifyInterval, b.broadcast)
	}
	b.mu.Unlock()
	if b.files != nil {
		b.files.write(r)
	} else {
		fmt.Fprint(os.Stderr, formatRecord(r))
	}
}

func (b *logBuffer) broadcast() {
	b.mu.Lock()
	b.notify = nil
	b.mu.Unlock()
	// 通知失败不影响留存，也不再记录日志，避免递归。
	_ = logsChanged.Broadcast(struct{}{})
}

func (b *logBuffer) flush() {
	if b.files != nil {
		b.files.flush()
	}
}

// snapshot 查询最近的匹配记录；limit 只限制返回量，不影响留存，0 表示不限制。
func (b *logBuffer) snapshot(minimum log.Level, query string, limit int) logSnapshot {
	query = strings.ToLower(strings.TrimSpace(query))
	b.mu.Lock()
	defer b.mu.Unlock()
	matches := []logEntry{}
	for _, entry := range b.entries {
		if entry.level > minimum {
			continue
		}
		if query == "" || strings.Contains(strings.ToLower("["+entry.Target+"] "+entry.Message), query) {
			matches = append(matches, entry)
		}
	}
	total := len(matches)
	if limit > 0 && total > limit {
		matches = matches[total-limit:]
	}
	return logSnapshot{matches, total, len(b.entries)}
}

func (b *logBuffer) clear() {
	b.mu.Lock()
	b.entries = nil
	b.mu.Unlock()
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
}) (logSnapshot, error) {
	level, err := parseLevel(args.Level)
	if err != nil {
		return logSnapshot{}, err
	}
	limit := 0
	if args.Limit != nil {
		limit = *args.Limit
	}
	return a.records.snapshot(level, args.Query, limit), nil
}

// ClearLogs 清空留存日志，并通知正在查看的页面。
func (a *App) ClearLogs() error {
	a.records.clear()
	return logsChanged.Broadcast(struct{}{})
}
