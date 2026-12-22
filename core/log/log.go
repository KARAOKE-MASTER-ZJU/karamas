// Package log 记录带目标标识的日志。核心只负责产生记录，留存和展示由宿主通过 SetSink 接管。
package log

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// Level 日志级别，数值越大越详细。
type Level int32

const (
	Off Level = iota
	Error
	Warn
	Info
	Debug
	Trace
)

var names = [...]string{"off", "error", "warn", "info", "debug", "trace"}

func (l Level) String() string {
	if l < 0 || int(l) >= len(names) {
		return "off"
	}
	return names[l]
}

// ParseLevel 按名称解析级别，不区分大小写。
func ParseLevel(name string) (Level, bool) {
	for i, n := range names {
		if strings.EqualFold(n, name) {
			return Level(i), true
		}
	}
	return Off, false
}

// Record 一条日志。
type Record struct {
	Time    time.Time
	Level   Level
	Target  string
	Message string
}

var (
	level atomic.Int32
	sink  atomic.Pointer[func(Record)]
)

func init() {
	level.Store(int32(Info))
	SetSink(func(r Record) {
		fmt.Fprintf(os.Stderr, "%s %-5s [%s] %s\n", r.Time.Format("15:04:05.000"), r.Level, r.Target, r.Message)
	})
}

// SetSink 替换日志去向，可在运行期间调用。
func SetSink(f func(Record)) { sink.Store(&f) }

// SetLevel 设置最详细的记录级别。
func SetLevel(l Level) { level.Store(int32(l)) }

// Enabled 报告指定级别当前是否会被记录。
func Enabled(l Level) bool { return int32(l) <= level.Load() }

// Write 直接写入一条记录，供宿主转写页面日志。
func Write(l Level, target, message string) {
	if Enabled(l) {
		(*sink.Load())(Record{Time: time.Now(), Level: l, Target: target, Message: message})
	}
}

// Logger 固定目标的日志入口。目标沿用 Rust 版名称，例如 DLNA1080、HLS、LAN。
type Logger struct{ target string }

// New 创建指定目标的日志入口。
func New(target string) Logger { return Logger{target} }

func (l Logger) logf(v Level, format string, args []any) {
	if Enabled(v) {
		Write(v, l.target, fmt.Sprintf(format, args...))
	}
}

func (l Logger) Errorf(format string, args ...any) { l.logf(Error, format, args) }
func (l Logger) Warnf(format string, args ...any)  { l.logf(Warn, format, args) }
func (l Logger) Infof(format string, args ...any)  { l.logf(Info, format, args) }
func (l Logger) Debugf(format string, args ...any) { l.logf(Debug, format, args) }
func (l Logger) Tracef(format string, args ...any) { l.logf(Trace, format, args) }
