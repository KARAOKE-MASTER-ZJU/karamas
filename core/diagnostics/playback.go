package diagnostics

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"karamas/core/cast/dlna"
	"karamas/core/media/server"
	"karamas/core/media/session"
	"karamas/core/model"
	"karamas/core/settings"
)

const prepareTimeout = 65 * time.Second

// Tester 在一台设备上执行播放测试，媒体由独立的本机服务提供，不影响正在进行的投屏。
type Tester struct {
	Location string

	settings *settings.DLNA
	mu       sync.Mutex
	server   *server.Server
}

// NewTester 创建指定设备的测试器，媒体服务按 dlna 决定是否只接受该设备取流。
func NewTester(location string, dlna *settings.DLNA) *Tester {
	return &Tester{Location: location, settings: dlna}
}

// Close 停止测试使用的媒体服务。
func (t *Tester) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.server != nil {
		t.server.Close()
		t.server = nil
	}
}

// Execute 执行一次播放测试，返回期间的全部请求。
func (t *Tester) Execute(ctx context.Context, test PlaybackTest) ([]Response, error) {
	kind, action := "AVTransport", ""
	args := []string{"InstanceID", "0"}
	switch test.Action {
	case "load":
	case "play":
		action, args = "Play", append(args, "Speed", "1")
	case "pause":
		action = "Pause"
	case "stop":
		action = "Stop"
	case "seek":
		if test.Seconds < 0 {
			return nil, errors.New("定位时间不能小于 0")
		}
		target := fmt.Sprintf("%02d:%02d:%02d", test.Seconds/3600, test.Seconds/60%60, test.Seconds%60)
		action, args = "Seek", append(args, "Unit", "REL_TIME", "Target", target)
	case "read":
		action = "GetPositionInfo"
	case "volume":
		if test.Volume < 0 || test.Volume > 100 {
			return nil, errors.New("音量范围为 0 到 100")
		}
		kind, action, args = "RenderingControl", "SetVolume", append(args, "Channel", "Master", "DesiredVolume", strconv.Itoa(test.Volume))
	case "readVolume":
		kind, action, args = "RenderingControl", "GetVolume", append(args, "Channel", "Master")
	default:
		return nil, fmt.Errorf("未知的播放测试：%s", test.Action)
	}
	info, err := DescribeDevice(ctx, t.Location)
	if err != nil {
		return nil, err
	}
	service := findService(info.Services, kind)
	if service == nil {
		return nil, fmt.Errorf("设备未返回 :%s: 服务", kind)
	}
	if test.Action == "load" {
		return t.load(ctx, service, test)
	}
	response, err := service.soap(ctx, action, args...)
	if err != nil {
		return nil, err
	}
	if action == "Stop" {
		t.Close()
	}
	return []Response{*response}, nil
}

func findService(services []Service, kind string) *Service {
	i := slices.IndexFunc(services, func(s Service) bool { return strings.Contains(s.ServiceType, ":"+kind+":") })
	if i < 0 {
		return nil
	}
	return &services[i]
}

// load 停止当前播放，设置测试媒体；设备接受后开始播放。
func (t *Tester) load(ctx context.Context, service *Service, test PlaybackTest) ([]Response, error) {
	if _, err := parseURL(test.SongURL); err != nil {
		return nil, err
	}
	if test.Direct && test.Format == model.DASH {
		return nil, errors.New("DASH 使用反向代理播放")
	}
	media, err := t.prepare(ctx, test)
	if err != nil {
		return nil, err
	}
	stopped, err := service.soap(ctx, "Stop", "InstanceID", "0")
	if err != nil {
		return nil, err
	}
	loaded, err := service.soap(ctx, "SetAVTransportURI", "InstanceID", "0",
		"CurrentURI", media.url, "CurrentURIMetaData", dlna.Metadata("诊断测试", media.url, media.mime))
	if err != nil {
		return nil, err
	}
	responses := []Response{*stopped, *loaded}
	loaded.Fields["取源格式"] = strings.ToUpper(string(media.Format))
	loaded.Fields["清晰度"] = media.Quality.Label()
	if _, fault := loaded.Fields["faultcode"]; fault || loaded.Error != nil || *loaded.Status != http.StatusOK {
		return responses, nil
	}
	played, err := service.soap(ctx, "Play", "InstanceID", "0", "Speed", "1")
	if err != nil {
		return nil, err
	}
	return append(responses, *played), nil
}

// testMedia 准备好的测试媒体，Choice 是实际使用的清晰度和取源方式。
type testMedia struct {
	model.Choice
	url, mime string
}

func (t *Tester) prepare(ctx context.Context, test PlaybackTest) (*testMedia, error) {
	srv, err := t.mediaServer(ctx)
	if err != nil {
		return nil, err
	}
	hlsDirect := test.Direct && test.Format == model.HLS
	allowed := []model.Format{test.Format}
	if hlsDirect {
		allowed = []model.Format{model.MP4, model.HLS}
	}
	current := srv.Sessions.Activate(session.Request{
		Song:      test.SongURL,
		Preferred: model.Choice{Quality: model.P720, Format: test.Format},
		Allowed:   allowed,
		HLSDirect: hlsDirect,
	})
	ctx, cancel := context.WithTimeoutCause(ctx, prepareTimeout, errors.New("准备测试媒体超时"))
	defer cancel()
	media, err := current.Prepare(ctx)
	if err != nil {
		return nil, err
	}
	result := &testMedia{Choice: current.Choice(), url: srv.URL(current.Path()), mime: media.MIME()}
	if test.Direct {
		if result.url, err = session.DirectURL(media, result.url); err != nil {
			return nil, err
		}
	}
	current.WarmSeek(0)
	return result, nil
}

// mediaServer 返回本次测试使用的媒体服务，首次加载媒体时启动。
func (t *Tester) mediaServer(ctx context.Context) (*server.Server, error) {
	u, err := parseURL(t.Location)
	if err != nil {
		return nil, err
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", u.Hostname())
	if err != nil || len(addresses) == 0 {
		return nil, cmp.Or(err, errors.New("设备地址没有 IPv4 地址"))
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.server == nil {
		if t.server, err = server.StartDiagnostic(addresses[0], t.settings); err != nil {
			return nil, err
		}
	}
	return t.server, nil
}
