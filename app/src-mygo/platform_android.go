package main

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"

	"karamas/app/src-mygo/android"
	"karamas/core/lan"
	"karamas/core/log"
)

// needsLocalNetworkPermission 访问局域网前是否要申请系统权限。
const needsLocalNetworkPermission = true

var networkLogger = log.New("ANDROID_NETWORK")

// watchPlatform 接收系统的网络变化和页面关闭通知。
func (a *App) watchPlatform() {
	android.OnNetworks(func(state android.Networks) {
		lan.SetInternet(state.Internet)
		var networks []lan.Network
		var hosts []lan.HostNetwork
		for _, network := range state.Networks {
			if network.Kind == "" {
				continue
			}
			kind := lan.Kind(network.Kind)
			hosts = append(hosts, lan.HostNetwork{Kind: kind, Addresses: network.Addresses})
			if kind == lan.WiFi || kind == lan.Ethernet {
				networks = append(networks, lan.Network{Handle: network.Handle, Addresses: network.Addresses})
			}
		}
		lan.SetNetworks(networks)
		lan.SetHostNetworks(hosts)
		lan.SetHotspotInterfaces(state.Hotspots)
	})
	// 事件在主线程上触发，断开会等待正在进行的启动，不能在这里等。
	android.OnClosed(func() {
		go func() {
			if err := a.DisconnectCasting(context.Background()); err != nil {
				logger.Warnf("关闭页面后结束投屏失败：%v", err)
			}
		}()
	})
	android.OnBack(func() { _ = androidBack.Broadcast(nil) })
	android.OnPlaybackReturned(func() {
		go func() {
			if err := a.output.set(context.Background(), "embedded"); err != nil {
				logger.Errorf("返回内嵌播放失败：%v", err)
			}
		}()
	})
}

func ensureNetworkAccess(ctx context.Context) error {
	network, err := android.EnsureAccess(ctx)
	if err != nil {
		return failure("ANDROID_NETWORK", err.Error())
	}
	networkLogger.Infof("默认网络：%s，接口=%s，地址=%s", network.Kind, network.Interface, strings.Join(network.Addresses, "，"))
	return nil
}

// acquireMulticast 取得搜索设备所需的组播权限，返回释放函数。
func acquireMulticast(ctx context.Context) (release func()) {
	if err := android.AcquireMulticast(ctx); err != nil {
		// 拿不到时照常主动搜索，有些设备仍能进行单播应答。
		networkLogger.Warnf("获取 SSDP 组播锁失败：%v", err)
		return func() {}
	}
	return func() {
		// 搜索被取消后也要释放。
		if err := android.ReleaseMulticast(context.WithoutCancel(ctx)); err != nil {
			networkLogger.Warnf("释放 SSDP 组播锁失败：%v", err)
		}
	}
}

func startCastingService(ctx context.Context, roomID string) error {
	return withCode("ANDROID_SERVICE", android.StartCasting(ctx, roomID))
}

func stopCastingService(ctx context.Context) error {
	return withCode("ANDROID_SERVICE", android.StopCasting(ctx))
}

// processAge 返回进程已运行的时间，读取失败时为 0。
func processAge() time.Duration {
	stat, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return 0
	}
	uptime, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	// 进程名可能含空格，从最后一个右括号之后数；starttime 是第 22 个字段。
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	up := strings.Fields(string(uptime))
	if len(fields) < 20 || len(up) == 0 {
		return 0
	}
	ticks, err := strconv.ParseFloat(fields[19], 64)
	if err != nil {
		return 0
	}
	now, err := strconv.ParseFloat(up[0], 64)
	if err != nil {
		return 0
	}
	// Android 内核的 USER_HZ 固定为 100。
	return time.Duration((now - ticks/100) * float64(time.Second))
}

// saveExport 让用户选择位置并保存日志，取消时返回 false。
func saveExport(_ *mygo.Window, path string) (bool, error) {
	target, err := mygo.Dialog.SaveCopy(path, filepath.Base(path))
	return target != "", withCode("LOG_SAVE", err)
}

// GetCellularInternet 返回双网分流状态。
func (a *App) GetCellularInternet(ctx context.Context) (android.CellularInternet, error) {
	state, err := android.GetCellularInternet(ctx)
	return state, withCode("ANDROID_NETWORK", err)
}

// SetCellularInternet 开关双网分流，返回等待接通后的状态。
func (a *App) SetCellularInternet(ctx context.Context, args enabledArgs) (android.CellularInternet, error) {
	state, err := android.SetCellularInternet(ctx, args.Enabled)
	return state, withCode("ANDROID_NETWORK", err)
}

// MoveToBackground 返回桌面。
func (a *App) MoveToBackground(ctx context.Context) error {
	return withCode("ANDROID_NAVIGATION", android.MoveToBackground(ctx))
}

var androidBack = mygo.NewEvent[any]("android-back")

// backPages 要求接管系统返回的窗口。播放文档和控制界面各自开关，互不影响。
var backPages = struct {
	sync.Mutex
	windows map[*mygo.Window]bool
}{windows: map[*mygo.Window]bool{}}

// InterceptBack 开启后系统返回改为通知页面，所有页面都关闭后才交还系统。
func (a *App) InterceptBack(ctx context.Context, args enabledArgs) error {
	backPages.Lock()
	defer backPages.Unlock()
	maps.DeleteFunc(backPages.windows, func(w *mygo.Window, _ bool) bool { return w.IsDestroyed() })
	if w := mygo.CallerWindow(ctx); args.Enabled {
		backPages.windows[w] = true
	} else {
		delete(backPages.windows, w)
	}
	return withCode("ANDROID_NAVIGATION", android.InterceptBack(ctx, len(backPages.windows) > 0))
}
