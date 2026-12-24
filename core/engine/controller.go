package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"sync"

	"karamas/core/bilibili"
	"karamas/core/cast"
	castbili "karamas/core/cast/bilibili"
	"karamas/core/cast/dlna"
	"karamas/core/cast/local"
	"karamas/core/media/server"
	"karamas/core/media/session"
	"karamas/core/model"
	"karamas/core/playlist"
	"karamas/core/settings"
)

// Controller 管理应用唯一的投屏会话，并保存跨会话保留的 DLNA 选项。
type Controller struct {
	Settings *settings.DLNA

	// lifecycle 串行启动和断开，避免同时修改当前会话。
	lifecycle sync.Mutex
	mu        sync.Mutex
	current   *Engine
}

// NewController 创建没有会话的控制器。
func NewController() *Controller {
	c := &Controller{Settings: settings.NewDLNA()}
	c.Settings.OnChange(c.notify)
	return c
}

func (c *Controller) notify() {
	if e := c.peek(); e != nil {
		e.notify()
	}
}

// Options 建立会话的共用参数。
type Options struct {
	ServerURL, RoomID string
	// Quality 初始清晰度和取源方式。
	Quality model.Choice
	Client  Client
}

func (c *Controller) peek() *Engine {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

// Current 返回当前会话，尚未连接时返回 ErrNotConnected。
func (c *Controller) Current() (*Engine, error) {
	if e := c.peek(); e != nil {
		return e, nil
	}
	return nil, ErrNotConnected
}

// StartDLNA 连接 DLNA 设备并进入房间。
func (c *Controller) StartDLNA(ctx context.Context, o Options, location string) error {
	return c.start(o, func() (*Engine, string, error) {
		logger.Infof("开始连接 DLNA 设备: %s, Room: %s", location, o.RoomID)
		device, err := dlna.DeviceFromURL(ctx, location)
		if err != nil {
			return nil, "", err
		}
		address, err := deviceIP(ctx, location)
		if err != nil {
			return nil, "", err
		}
		srv, err := server.Start(address, c.Settings)
		if err != nil {
			return nil, "", err
		}
		return c.assemble(o, dlna.NewCaster(device, srv, c.Settings, o.Quality, c.notify), srv), device.Name, nil
	})
}

// StartLocal 进入房间并由本机播放；send 把操作交给宿主的播放器。
func (c *Controller) StartLocal(o Options, send func(local.Command) error) error {
	return c.start(o, func() (*Engine, string, error) {
		srv, err := server.StartLocal()
		if err != nil {
			return nil, "", err
		}
		return c.assemble(o, local.NewCaster(srv, o.Quality, send), srv), "本机播放", nil
	})
}

// StartBilibili 连接小电视并进入房间。
func (c *Controller) StartBilibili(o Options, account *bilibili.Session, deviceBUVID, senderBUVID string) error {
	return c.start(o, func() (*Engine, string, error) {
		caster := castbili.NewCaster(account, deviceBUVID, senderBUVID, o.Quality.Quality)
		return c.assemble(o, caster, nil), "小电视", nil
	})
}

func (c *Controller) assemble(o Options, caster cast.Caster, srv *server.Server) *Engine {
	durations := &session.Durations{}
	if srv != nil {
		durations = &srv.Sessions.Durations
	}
	e := newEngine(caster, durations, c.Settings, func(onSong func(string)) *playlist.Manager {
		return playlist.NewManager(o.ServerURL, o.RoomID, onSong)
	})
	if srv != nil {
		e.closeServer = srv.Close
	}
	return e
}

func (c *Controller) start(o Options, connect func() (e *Engine, target string, err error)) error {
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	c.stop()
	e, target, err := connect()
	if err != nil {
		return err
	}
	e.remote = playlist.NewRemote(registration(o.Client, e.caster.Kind(), target), o.Client.Enabled)
	e.start()
	c.mu.Lock()
	c.current = e
	c.mu.Unlock()
	logger.Infof("房间连接成功: %s", o.RoomID)
	return nil
}

func (c *Controller) stop() {
	c.mu.Lock()
	previous := c.current
	c.current = nil
	c.mu.Unlock()
	if previous != nil {
		previous.close()
	}
}

// Stop 结束当前会话并释放媒体服务，会等待正在进行的启动。
func (c *Controller) Stop() {
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	c.stop()
}

// Abandon 立即结束当前会话，只在应用退出时使用，不等待正在进行的启动。
func (c *Controller) Abandon() { c.stop() }

// SetRemoteEnabled 修改当前会话的遥控开关；未连接或等待期间断开时由宿主保存偏好。
func (c *Controller) SetRemoteEnabled(ctx context.Context, enabled bool) error {
	// 等正在进行的启动完成；点歌台确认前不占用 lifecycle，期间可以断开。
	c.lifecycle.Lock()
	e := c.peek()
	c.lifecycle.Unlock()
	if e == nil {
		return nil
	}
	ctx, cancel := e.command(ctx)
	defer cancel()
	err := e.remote.SetEnabled(ctx, enabled)
	if errors.Is(err, errStopped) {
		return nil
	}
	return err
}

// deviceIP 解析设备地址，媒体服务据此选择最接近的本机地址。
func deviceIP(ctx context.Context, location string) (netip.Addr, error) {
	address, err := url.Parse(location)
	if err != nil {
		return netip.Addr{}, err
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", address.Hostname())
	if err != nil {
		return netip.Addr{}, err
	}
	if len(ips) == 0 {
		return netip.Addr{}, fmt.Errorf("设备地址未解析到 IPv4 地址")
	}
	return ips[0].Unmap(), nil
}
