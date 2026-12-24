package main

import (
	"context"
	"net/url"
	"strings"

	"github.com/egoist/mygo"

	"karamas/core/bilibili"
	"karamas/core/cast/local"
	"karamas/core/engine"
	"karamas/core/model"
)

// localCommand 把核心的播放操作发给播放文档，nil 表示清除播放器。
var localCommand = mygo.NewEvent[*local.Command]("local-playback-command")

// httpURL 校验页面输入，避免把非 HTTP 地址交给设备或房间接口。
func httpURL(value string) (*url.URL, error) {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return nil, failure("INVALID_ARGUMENT", "请输入有效的 HTTP 或 HTTPS 地址")
	}
	return u, nil
}

// roomAddress 校验点歌台地址和房间号。
func roomAddress(serverURL, roomID string) (*url.URL, string, error) {
	u, err := httpURL(serverURL)
	if err != nil {
		return nil, "", err
	}
	roomID = strings.TrimSpace(roomID)
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || roomID == "" {
		return nil, "", failure("INVALID_ARGUMENT", "服务器地址不能带查询参数或片段，房间号不能为空")
	}
	return u, roomID, nil
}

func validAppID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	return strings.IndexFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')
	}) < 0
}

// quality 页面使用的清晰度，Format 为 nil 表示不指定取源方式。
type quality struct {
	QN     uint32        `json:"qn"`
	Format *model.Format `json:"format"`
}

func (q quality) parse() (model.Quality, error) {
	value, ok := model.QualityFromQN(q.QN)
	if !ok {
		return 0, failure("INVALID_ARGUMENT", "不支持的清晰度")
	}
	if q.Format != nil {
		if _, ok := model.ParseFormat(string(*q.Format)); !ok {
			return 0, failure("INVALID_ARGUMENT", "不支持的取源方式")
		}
	}
	return value, nil
}

// castTarget 投屏目标，字段按 Kind 取用。
type castTarget struct {
	// Kind local、dlna 或 bilibili。
	Kind        string            `json:"kind"`
	Location    string            `json:"location"`
	Session     *bilibili.Session `json:"session"`
	DeviceBUVID string            `json:"deviceBuvid"`
	SenderBUVID string            `json:"senderBuvid"`
}

// StartCasting 按目标启动投屏会话，取代正在进行的会话。
func (a *App) StartCasting(ctx context.Context, args struct {
	ServerURL      string     `json:"serverUrl"`
	RoomID         string     `json:"roomId"`
	AppID          string     `json:"appId"`
	RemoteName     string     `json:"remoteName"`
	RemoteControl  bool       `json:"remoteControl"`
	Target         castTarget `json:"target"`
	InitialQuality quality    `json:"initialQuality"`
}) (err error) {
	// 页面关闭会取消 ctx，启动和断开都照常做完。
	ctx = context.WithoutCancel(ctx)
	// 从检查参数和权限起就持有，CastingResult 才能等到这次启动的结果。
	a.casting.Lock()
	defer a.casting.Unlock()
	defer func() { a.startErr = err }()
	level, err := args.InitialQuality.parse()
	if err != nil {
		return err
	}
	server, roomID, err := roomAddress(args.ServerURL, args.RoomID)
	if err != nil {
		return err
	}
	appID := strings.TrimSpace(args.AppID)
	if !validAppID(appID) {
		return failure("INVALID_ARGUMENT", "客户端标识无效")
	}
	options := engine.Options{
		ServerURL: strings.TrimRight(server.String(), "/"),
		RoomID:    roomID,
		Quality:   model.Choice{Quality: level, Format: model.MP4},
		Client:    engine.Client{Enabled: args.RemoteControl, AppID: appID, Name: args.RemoteName},
	}
	if args.InitialQuality.Format != nil {
		options.Quality.Format = *args.InitialQuality.Format
	}
	if args.Target.Kind == "dlna" {
		if _, err := httpURL(args.Target.Location); err != nil {
			return err
		}
		if err := ensureNetworkAccess(ctx); err != nil {
			return err
		}
	}
	if err := ensureRoomAccess(ctx, server); err != nil {
		return err
	}
	if err := a.prepareStorage(); err != nil {
		return err
	}
	// 在仍可见时启动前台服务，避免连接设备期间切后台后无法再启动。
	if err := startCastingService(ctx, roomID); err != nil {
		return err
	}
	if err := localCommand.Broadcast(nil); err != nil {
		return failure("LOCAL_COMMAND", err.Error())
	}
	switch args.Target.Kind {
	case "local":
		err = a.engine.StartLocal(options, func(command local.Command) error { return localCommand.Broadcast(&command) })
	case "dlna":
		err = a.engine.StartDLNA(ctx, options, args.Target.Location)
	case "bilibili":
		err = a.engine.StartBilibili(options, args.Target.Session, args.Target.DeviceBUVID, args.Target.SenderBUVID)
	default:
		err = failure("INVALID_ARGUMENT", "不支持的投屏目标")
	}
	if err != nil {
		if stopErr := stopCastingService(ctx); stopErr != nil {
			logger.Warnf("启动失败后停止 Android 投屏服务失败：%v", stopErr)
		}
	}
	return err
}

// DisconnectCasting 结束当前会话，释放后台任务和媒体服务。
func (a *App) DisconnectCasting(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	a.casting.Lock()
	defer a.casting.Unlock()
	a.startErr = nil
	a.engine.Stop()
	if err := localCommand.Broadcast(nil); err != nil {
		return failure("LOCAL_COMMAND", err.Error())
	}
	return stopCastingService(ctx)
}

// CastingResult 等正在进行的启动或断开做完，返回是否已连接，启动失败时返回它的错误。
// 发起操作的页面关闭后收不到结果，由留下的页面调用。
func (a *App) CastingResult() (bool, error) {
	a.casting.Lock()
	defer a.casting.Unlock()
	if a.startErr != nil {
		return false, a.startErr
	}
	_, err := a.engine.Current()
	return err == nil, nil
}

type enabledArgs struct {
	Enabled bool `json:"enabled"`
}

// SetRemoteControlEnabled 切换当前会话的网页遥控。
func (a *App) SetRemoteControlEnabled(ctx context.Context, args enabledArgs) error {
	return a.engine.SetRemoteEnabled(ctx, args.Enabled)
}

// SetDlnaDirect 设置 DLNA 后续媒体加载是否由设备直连。
func (a *App) SetDlnaDirect(args enabledArgs) { a.engine.Settings.SetDirect(args.Enabled) }

// SetDlnaHlsDirect 设置 DLNA 是否允许 HLS 播放，适用于反向代理和直连模式。
func (a *App) SetDlnaHlsDirect(args enabledArgs) { a.engine.Settings.SetHLS(args.Enabled) }

// SetProxyDeviceOnly 设置媒体代理是否仅允许当前连接设备访问。
func (a *App) SetProxyDeviceOnly(args enabledArgs) { a.engine.Settings.SetDeviceOnly(args.Enabled) }

// DefaultDeviceName 网页遥控使用的默认设备名称。
func (a *App) DefaultDeviceName() string { return engine.DefaultClientName() }
