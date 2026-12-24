package dlna

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"karamas/core/lan"
	"karamas/core/log"
	"karamas/core/upstream"
	"karamas/core/xmltree"
)

var discoveryLog = log.New("DLNA_DISCOVERY")

const (
	descriptionTimeout     = 3 * time.Second
	descriptionConcurrency = 8
	maxDescriptionBytes    = 1 << 20
)

// Device 一台 DLNA 设备。
type Device struct {
	Name     string
	Location string
	// UDN 描述中没有时为空，设备照常可用。
	UDN string

	kind string
	// urlBase 描述指定的相对地址基准，没有时为空。
	urlBase  string
	services []*service
	// via 搜索时收到它回应的本机地址；手动输入或由公告发现时为零值。
	via netip.Addr
}

type service struct {
	kind, controlURL string
	// working 成功过的控制地址，还没有时为 nil。
	working atomic.Pointer[controlEndpoint]
}

func (d *Device) serviceKinds() []string {
	kinds := make([]string, len(d.services))
	for i, s := range d.services {
		kinds[i] = s.kind
	}
	return kinds
}

// fetchDevice 下载并解析设备描述，错误不带描述地址中的查询参数。
func fetchDevice(ctx context.Context, location string) (*Device, error) {
	u, err := url.Parse(location)
	if err != nil || u.Host == "" {
		return nil, errors.New("无法解析设备XML URL")
	}
	if u.Fragment = ""; u.Path == "" {
		u.Path = "/"
	}
	ctx, cancel := context.WithTimeout(ctx, descriptionTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("无法解析设备XML URL")
	}
	resp, err := lan.Client.Do(req)
	if err != nil {
		return nil, upstream.StripURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("设备返回 HTTP %d", resp.StatusCode)
	}
	body, err := upstream.ReadBody(resp.Body, maxDescriptionBytes)
	if err != nil {
		return nil, err
	}
	return parseDevice(u.String(), body)
}

func parseDevice(location string, body []byte) (*Device, error) {
	root, err := xmltree.Parse(body)
	if err != nil {
		return nil, fmt.Errorf("设备描述不是有效的 XML：%w", err)
	}
	node := root.Find("device")
	if node.Child("deviceType") == nil || node.Child("friendlyName") == nil {
		return nil, errors.New("设备描述缺少类型或名称")
	}
	d := &Device{
		Name:     node.Child("friendlyName").Text(),
		Location: location,
		UDN:      node.Child("UDN").Text(),
		kind:     node.Child("deviceType").Text(),
		urlBase:  root.Child("URLBase").Text(),
	}
	if list := node.Child("serviceList"); list != nil {
		for _, s := range list.Children {
			d.services = append(d.services, &service{kind: s.Child("serviceType").Text(), controlURL: s.Child("controlURL").Text()})
		}
	}
	return d, nil
}

// DeviceFromURL 读取描述地址对应的设备，用于手动输入和不支持组播的网络。
func DeviceFromURL(ctx context.Context, location string) (*Device, error) {
	started := time.Now()
	at := endpoint(location)
	discoveryLog.Infof("手动连接开始：描述地址=%s，超时=%dms", at, descriptionTimeout.Milliseconds())
	d, err := fetchDevice(ctx, location)
	if err != nil {
		if upstream.IsTimeout(err) {
			err = errors.New("连接设备或获取描述文件超时")
		}
		discoveryLog.Errorf("手动连接失败：步骤=获取/解析设备描述，描述地址=%s，耗时=%dms，错误=%v", at, time.Since(started).Milliseconds(), err)
		return nil, err
	}
	discoveryLog.Infof("手动连接成功：名称=%s，描述地址=%s，类型=%s，服务=%v，耗时=%dms", d.Name, at, d.kind, d.serviceKinds(), time.Since(started).Milliseconds())
	return d, nil
}

type candidate struct {
	location string
	via      netip.Addr
}

type described struct {
	device *Device
	err    error
}

// Discover 搜索局域网设备，每确认一台可用设备调用一次 onDevice；没有设备时返回空列表。
// onDevice 总在同一个协程里依次调用。
func Discover(ctx context.Context, onDevice func(*Device)) ([]*Device, error) {
	started := time.Now()
	discoveryLog.Infof("自动搜索开始：并行进行主动探测和 SSDP 公告监听，描述超时=%ds，并发=%d", int(descriptionTimeout.Seconds()), descriptionConcurrency)
	candidates := make(chan candidate)
	var searchErr error
	go func() {
		defer close(candidates)
		searchErr = discoverLocations(ctx, func(location string, via netip.Addr) { candidates <- candidate{location, via} })
	}()
	// 描述请求不等待探测窗口结束；探测结束后通道关闭，再等剩余请求完成。
	devices := collect(ctx, candidates, started, onDevice)
	if searchErr != nil {
		return nil, searchErr
	}
	return devices, nil
}

// collect 并发读取设备描述并逐个通知渲染器，直到 candidates 关闭。
func collect(ctx context.Context, candidates <-chan candidate, started time.Time, onDevice func(*Device)) []*Device {
	results := make(chan described)
	go func() {
		defer close(results)
		var wg sync.WaitGroup
		defer wg.Wait()
		slots := make(chan struct{}, descriptionConcurrency)
		for c := range candidates {
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				results <- describe(ctx, c)
			})
		}
	}()
	devices := []*Device{}
	seen := make(map[string]bool)
	var events, duplicates, filtered, failed int
	for r := range results {
		events++
		d := r.device
		switch {
		case r.err != nil:
			failed++
		case seen[d.Location]:
			duplicates++
		case !strings.Contains(d.kind, "MediaRenderer"):
			seen[d.Location] = true
			filtered++
			discoveryLog.Infof("忽略设备：原因=非MediaRenderer，类型=%s，描述地址=%s", d.kind, endpoint(d.Location))
		default:
			seen[d.Location] = true
			discoveryLog.Infof("发现设备：名称=%s，描述地址=%s，类型=%s，服务=%v", d.Name, endpoint(d.Location), d.kind, d.serviceKinds())
			devices = append(devices, d)
			onDevice(d)
		}
	}
	discoveryLog.Infof("自动搜索结束：结果项=%d，可用设备=%d，重复=%d，过滤=%d，错误=%d，耗时=%dms", events, len(devices), duplicates, filtered, failed, time.Since(started).Milliseconds())
	if events == 0 {
		discoveryLog.Warnf("自动搜索未收到设备描述地址")
	} else if len(devices) == 0 {
		discoveryLog.Warnf("未发现可用的 MediaRenderer 设备")
	}
	return devices
}

func describe(ctx context.Context, c candidate) described {
	at, started := endpoint(c.location), time.Now()
	discoveryLog.Infof("获取发现的设备描述：地址=%s", at)
	d, err := fetchDevice(ctx, c.location)
	if err != nil {
		if upstream.IsTimeout(err) {
			err = errors.New("获取设备描述超时")
		}
		discoveryLog.Errorf("设备描述获取失败：地址=%s，耗时=%dms，错误=%v", at, time.Since(started).Milliseconds(), err)
		return described{err: err}
	}
	d.via = c.via
	discoveryLog.Infof("设备描述解析成功：地址=%s，耗时=%dms", at, time.Since(started).Milliseconds())
	return described{device: d}
}
