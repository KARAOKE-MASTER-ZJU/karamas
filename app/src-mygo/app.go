package main

import (
	"context"
	"net/url"
	"os"
	"sync"

	"github.com/egoist/mygo"

	"karamas/app/src-mygo/logs"
	"karamas/app/src-mygo/output"
	"karamas/app/src-mygo/sessions"
	"karamas/app/src-mygo/updater"
	"karamas/core/diagnostics"
	"karamas/core/engine"
	"karamas/core/media/cache"
)

// App 提供页面可调用的全部命令，页面命令 snake_case 对应同名的导出方法。
// 播放状态由核心持有，这里只保存接入所需的资源。
type App struct {
	directories directories
	records     *logs.Buffer
	startup     *startupTimer
	engine      *engine.Controller
	output      *output.Output
	updates     *updater.Updater
	// sessionMu 让会话文件和内存中的登录状态一起修改。
	sessionMu sync.Mutex
	sessions  *sessions.Store

	// casting 串行启动、断开和安装更新，避免停掉另一次启动刚开启的 Android 投屏服务。
	// 持有期间会等待主线程，不能在主线程上获取。
	casting sync.Mutex
	// startErr 最近一次启动的错误，断开后清除，由 casting 保护。
	startErr error

	loginMu sync.Mutex
	// cancelLogin 正在进行的扫码登录，取消后立即清空，不等它返回就能重新登录。
	cancelLogin *context.CancelFunc

	testerMu sync.Mutex
	tester   *diagnostics.Tester

	storageMu    sync.Mutex
	storageReady bool
}

func newApp(directories directories, records *logs.Buffer, startup *startupTimer) *App {
	return &App{
		directories: directories,
		records:     records,
		startup:     startup,
		engine:      engine.NewController(),
		output:      output.New(appName),
		updates:     updater.New(directories.cache),
		sessions:    sessions.New(directories.data),
	}
}

// shutdown 释放会话和后台任务，不等待正在进行的启动。
func (a *App) shutdown() {
	a.engine.Abandon()
	a.CancelBilibiliLogin()
}

// prepareStorage 首次使用时创建数据目录并初始化媒体缓存；失败时允许后续调用重试。
func (a *App) prepareStorage() error {
	a.storageMu.Lock()
	defer a.storageMu.Unlock()
	if a.storageReady {
		return nil
	}
	if err := os.MkdirAll(a.directories.data, 0o755); err != nil {
		return failure("STORAGE_ERROR", err.Error())
	}
	if err := cache.SetRoot(a.directories.cache); err != nil {
		return failure("STORAGE_ERROR", err.Error())
	}
	a.storageReady = true
	return nil
}

// emptyArgs 用于不带参数的命令：Channel 必须排在参数对象之后。
type emptyArgs struct{}

// Emit 把页面发出的事件转给所有窗口。
func (a *App) Emit(args struct {
	Event   string `json:"event"`
	Payload any    `json:"payload"`
}) error {
	event, ok := pageEvents[args.Event]
	if !ok {
		return failure("INVALID_ARGUMENT", "未知事件："+args.Event)
	}
	return event.Broadcast(args.Payload)
}

// 页面之间互相通知的事件，经外壳转发到控制界面和播放文档。
var pageEvents = map[string]*mygo.Event[any]{}

func pageEvent(name string) *mygo.Event[any] {
	event := mygo.NewEvent[any](name)
	pageEvents[name] = event
	return event
}

var (
	_ = pageEvent("local-playback-report")
	_ = pageEvent("casting-connection-changed")
	_ = pageEvent("casting-connection-request")
)

// GetVersion 返回应用版本。
func (a *App) GetVersion() string { return mygo.App.Version() }

// OpenUrl 用系统默认程序打开网页。
func (a *App) OpenUrl(args struct {
	URL string `json:"url"`
}) error {
	u, err := url.Parse(args.URL)
	if err != nil || u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "mailto" {
		return failure("INVALID_ARGUMENT", "无法打开此链接")
	}
	return mygo.Shell.OpenExternal(args.URL)
}
