// Package engine 管理投屏会话的生命周期，协调歌单、设备和媒体服务，并提供面向宿主的控制接口。
package engine

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"karamas/core/cast"
	"karamas/core/log"
	"karamas/core/media/session"
	"karamas/core/playlist"
	"karamas/core/settings"
)

var logger = log.New("ENGINE")

var (
	// ErrNotConnected 尚未建立投屏会话。
	ErrNotConnected = errors.New("尚未连接投屏会话")
	errStopped      = errors.New("投屏会话已结束")
	errHalted       = errors.New("已停止投屏")
	errSuperseded   = errors.New("已被新的播放请求接管")
)

// Engine 一次投屏会话，由 Controller 创建和关闭。
type Engine struct {
	caster    cast.Caster
	playlist  *playlist.Manager
	gate      *playlist.Gate
	durations *session.Durations
	settings  *settings.DLNA
	remote    *playlist.Remote

	ctx    context.Context
	cancel context.CancelCauseFunc
	// closeServer 停止本会话的媒体服务，没有媒体服务时为 nil。
	closeServer func()

	playing atomic.Bool
	volume  atomic.Int32
	// volumeControl 串行音量查询与设置，并保护 lastVolume。
	volumeControl lock
	// lastVolume 上次从设备读到的音量，未读到时为 -1。
	lastVolume int

	// playback 保证同一时间只有一个起播、暂停或停止命令。
	playback lock
	// control 在控制命令期间持有，采样遇到时跳过；revision 用于丢弃命令之前发出的查询。
	control  lock
	revision uint64

	activeMu sync.Mutex
	active   *playTask

	wake chan struct{}
}

// newEngine 组装会话；start 之前不产生后台任务。
func newEngine(caster cast.Caster, durations *session.Durations, dlna *settings.DLNA, newManager func(onSong func(string)) *playlist.Manager) *Engine {
	ctx, cancel := context.WithCancelCause(context.Background())
	e := &Engine{
		caster:        caster,
		durations:     durations,
		settings:      dlna,
		ctx:           ctx,
		cancel:        cancel,
		volumeControl: newLock(),
		lastVolume:    -1,
		playback:      newLock(),
		control:       newLock(),
		wake:          make(chan struct{}, 1),
	}
	e.playing.Store(true)
	e.playlist = newManager(func(url string) { go e.play(url) })
	e.gate = e.playlist.Gate
	return e
}

// start 启动歌单同步、设备状态查询和遥控任务，均随会话结束。
func (e *Engine) start() {
	go e.playlist.Run(e.ctx, e.remote)
	// 三项各自计时：设备查询迟迟不返回时，进度显示和自动切歌仍要继续。
	go e.every(time.Second, e.refreshPlayback)
	go e.every(time.Second, func(ctx context.Context) { e.sampleProgress(ctx) })
	go e.every(time.Second, e.refreshVolume)
	if e.remote != nil {
		go e.runRemoteCommands()
		go e.reportRemote()
	}
}

func (e *Engine) every(interval time.Duration, task func(context.Context)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		task(e.ctx)
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// close 结束会话。设备上的播放不受影响。
func (e *Engine) close() {
	e.cancel(errStopped)
	e.caster.Close()
	if e.closeServer != nil {
		e.closeServer()
	}
}

func (e *Engine) stopped() bool { return e.ctx.Err() != nil }

// notify 让遥控立即上报一次状态。
func (e *Engine) notify() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// command 返回改变播放状态的命令使用的 ctx，只随会话结束而取消。页面跳转或关闭会取消调用，
// 命令中途停下会留下只做了一半的状态，例如设备已停止、新媒体还没加载。
func (e *Engine) command(ctx context.Context) (context.Context, context.CancelFunc) {
	return e.bind(context.WithoutCancel(ctx))
}

// bind 让调用同时受调用方和会话的取消约束，用于查询和播放器的状态回报。
func (e *Engine) bind(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	// AfterFunc 在另一个协程里取消，会话已结束时要当场取消，否则命令仍会发给设备。
	if e.stopped() {
		cancel(context.Cause(e.ctx))
	}
	stop := context.AfterFunc(e.ctx, func() { cancel(context.Cause(e.ctx)) })
	return ctx, func() { stop(); cancel(nil) }
}

// beginControl 开始一次控制命令：执行期间跳过采样，之前发出的查询结果作废。
func (e *Engine) beginControl(ctx context.Context) (release func(), err error) {
	if err := e.control.Lock(ctx); err != nil {
		return nil, err
	}
	e.revision++
	return e.control.Unlock, nil
}

func (e *Engine) halted() bool {
	e.gate.Lock()
	defer e.gate.Unlock()
	return e.gate.Halted()
}
