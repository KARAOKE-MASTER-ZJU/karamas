package main

import (
	"context"

	"github.com/egoist/mygo"

	"karamas/core/diagnostics"
)

// deviceAccess 校验设备地址并取得局域网权限。
func deviceAccess(ctx context.Context, location string) error {
	if _, err := httpURL(location); err != nil {
		return err
	}
	return ensureNetworkAccess(ctx)
}

// testerFor 返回指定设备的测试器，换设备时关闭上一个。
func (a *App) testerFor(location string) *diagnostics.Tester {
	a.testerMu.Lock()
	defer a.testerMu.Unlock()
	if a.tester == nil || a.tester.Location != location {
		if a.tester != nil {
			a.tester.Close()
		}
		a.tester = diagnostics.NewTester(location, a.engine.Settings)
	}
	return a.tester
}

// DiagnosticDevice 读取设备描述。
func (a *App) DiagnosticDevice(ctx context.Context, args struct {
	Location string `json:"location"`
}) (*diagnostics.DeviceInfo, error) {
	if err := deviceAccess(ctx, args.Location); err != nil {
		return nil, err
	}
	return diagnostics.DescribeDevice(ctx, args.Location)
}

// DiagnosticService 读取一项服务的描述。
func (a *App) DiagnosticService(ctx context.Context, args struct {
	Location  string `json:"location"`
	ServiceID string `json:"serviceId"`
}) (*diagnostics.ServiceInfo, error) {
	if err := deviceAccess(ctx, args.Location); err != nil {
		return nil, err
	}
	return diagnostics.DescribeService(ctx, args.Location, args.ServiceID)
}

// DiagnosticQuery 调用服务动作并返回实际请求与响应。
func (a *App) DiagnosticQuery(ctx context.Context, args struct {
	Location  string            `json:"location"`
	ServiceID string            `json:"serviceId"`
	Action    string            `json:"action"`
	Args      map[string]string `json:"args"`
}) (*diagnostics.Response, error) {
	if err := deviceAccess(ctx, args.Location); err != nil {
		return nil, err
	}
	return diagnostics.Query(ctx, args.Location, args.ServiceID, args.Action, args.Args)
}

// DiagnosticPlayback 执行一次播放测试。
func (a *App) DiagnosticPlayback(ctx context.Context, args struct {
	Location string                   `json:"location"`
	Test     diagnostics.PlaybackTest `json:"test"`
}) ([]diagnostics.Response, error) {
	if err := deviceAccess(ctx, args.Location); err != nil {
		return nil, err
	}
	if err := a.prepareStorage(); err != nil {
		return nil, err
	}
	return a.testerFor(args.Location).Execute(ctx, args.Test)
}

// DiagnosticFunctions 自动测试设备的各项功能，进展通过 onCheck 交给页面。
func (a *App) DiagnosticFunctions(ctx context.Context, args struct {
	Location string `json:"location"`
	SongURL  string `json:"songUrl"`
}, onCheck *mygo.Channel[diagnostics.FunctionCheck]) error {
	if _, err := httpURL(args.SongURL); err != nil {
		return err
	}
	if err := deviceAccess(ctx, args.Location); err != nil {
		return err
	}
	if err := a.prepareStorage(); err != nil {
		return err
	}
	return a.testerFor(args.Location).TestFunctions(ctx, args.SongURL, func(check diagnostics.FunctionCheck) {
		_ = onCheck.Send(check)
	})
}

// DiagnosticLatency 测量一次请求的耗时。
func (a *App) DiagnosticLatency(ctx context.Context, args struct {
	URL string `json:"url"`
	LAN bool   `json:"lan"`
}) (*diagnostics.Response, error) {
	address, err := httpURL(args.URL)
	if err != nil {
		return nil, err
	}
	if err := ensureRoomAccess(ctx, address); err != nil {
		return nil, err
	}
	return diagnostics.Latency(ctx, args.URL, args.LAN)
}
