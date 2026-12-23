package dlna

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"karamas/core/lan"
)

const deviceHost = "http://192.0.2.9:49152"

type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// serveDevice 让 lan.Client 的请求全部由 handler 处理，走内存连接，可在 synctest 中使用。
func serveDevice(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	l := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	server := &http.Server{Handler: handler}
	go server.Serve(l)
	original := lan.Client
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		client, device := net.Pipe()
		select {
		case l.conns <- device:
			return client, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	lan.Client = &http.Client{Transport: transport, CheckRedirect: original.CheckRedirect}
	t.Cleanup(func() {
		lan.Client = original
		transport.CloseIdleConnections()
		server.Close()
	})
}

// hang 不再答复，直到对方断开。服务端读完请求体后才能感知断开。
func hang(r *http.Request) {
	io.Copy(io.Discard, r.Body)
	<-r.Context().Done()
}

func description(kind, extra string) string {
	return fmt.Sprintf(`<root xmlns="urn:schemas-upnp-org:device-1-0"><device>
<deviceType>urn:schemas-upnp-org:device:%s:1</deviceType>
<friendlyName>Test renderer</friendlyName>%s<serviceList><service>
<serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType>
<serviceId>urn:upnp-org:serviceId:AVTransport</serviceId>
<SCPDURL>/service.xml</SCPDURL><controlURL>/actual/control</controlURL>
<eventSubURL>/events</eventSubURL></service></serviceList></device></root>`, kind, extra)
}

// 重复、非渲染器和解析失败的结果不能进入列表，也不能影响有效设备。
func TestDiscoveryKeepsOnlyDistinctRenderers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		serveDevice(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/":
				io.WriteString(w, description("MediaRenderer", ""))
			case "/server.xml":
				io.WriteString(w, description("MediaServer", ""))
			default:
				io.WriteString(w, "not XML")
			}
		})
		candidates := make(chan candidate)
		notified := make(chan *Device, 4)
		result := make(chan []*Device)
		go func() {
			result <- collect(t.Context(), candidates, time.Now(), func(d *Device) { notified <- d })
		}()
		candidates <- candidate{location: deviceHost + "/", via: netip.MustParseAddr("192.0.2.1")}
		// 设备须在搜索结束前就通知界面。
		if d := <-notified; d.Name != "Test renderer" || d.via.String() != "192.0.2.1" {
			t.Fatalf("设备 = %+v", d)
		}
		for _, path := range []string{"", "/server.xml", "/broken.xml"} {
			candidates <- candidate{location: deviceHost + path}
		}
		close(candidates)
		if devices := <-result; len(devices) != 1 || len(notified) != 0 {
			t.Fatalf("设备 %d 台，多余通知 %d 次", len(devices), len(notified))
		}
	})
}

// UDN 是可选的：描述带 UDN 时能读到，不带时设备照常可用，只是不参与合并。
func TestUDNIsOptional(t *testing.T) {
	for element, want := range map[string]string{"<UDN>uuid:42e9cb30</UDN>": "uuid:42e9cb30", "": ""} {
		d, err := parseDevice(deviceHost+"/", []byte(description("MediaRenderer", element)))
		if err != nil || d.UDN != want || d.via.IsValid() {
			t.Errorf("%q：设备 = %+v，错误 = %v", element, d, err)
		}
	}
}

func TestManualConnectionTimesOutWhenDeviceDoesNotReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		serveDevice(t, func(_ http.ResponseWriter, r *http.Request) { hang(r) })
		started := time.Now()
		_, err := DeviceFromURL(t.Context(), deviceHost+"/description.xml")
		if err == nil || time.Since(started) > 10*time.Second {
			t.Fatalf("错误 = %v，耗时 %s", err, time.Since(started))
		}
	})
}

// 描述地址的主机、端口和路径用于局域网排查，账号和参数不能进日志。
func TestLoggedEndpointDropsCredentials(t *testing.T) {
	got := endpoint("http://user:password@192.168.1.2:9958/description.xml?token=secret#fragment")
	if got != "http://192.168.1.2:9958/description.xml" {
		t.Fatal(got)
	}
	if got := endpoint("not a url"); got != "<无效描述地址>" {
		t.Fatal(got)
	}
}

const fault = `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
<s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring>
<detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0">
<errorCode>718</errorCode><errorDescription>Invalid &amp; unsupported</errorDescription>
</UPnPError></detail></s:Fault></s:Body></s:Envelope>`

func soapOK(w io.Writer, action, fields string) {
	fmt.Fprintf(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:%sResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">%s</u:%[1]sResponse></s:Body></s:Envelope>`, action, fields)
}

func renderer(t *testing.T) *Device {
	t.Helper()
	d, err := parseDevice(deviceHost+"/", []byte(description("MediaRenderer", "")))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// 签名参数里的 & 和百分号编码须原样到达设备。
func TestMediaURLReachesDeviceUnchanged(t *testing.T) {
	const original = "https://cdn.example/video.mp4?token=a%2Bb&expires=42"
	var action, body string
	serveDevice(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		action, body = r.Header.Get("SOAPAction"), string(data)
		soapOK(w, "SetAVTransportURI", "")
	})
	if err := renderer(t).setURI(t.Context(), original, ""); err != nil {
		t.Fatal(err)
	}
	if action != `"urn:schemas-upnp-org:service:AVTransport:1#SetAVTransportURI"` {
		t.Errorf("SOAPAction = %s", action)
	}
	if !strings.Contains(body, "<CurrentURI>https://cdn.example/video.mp4?token=a%2Bb&amp;expires=42</CurrentURI>") {
		t.Errorf("请求体 = %s", body)
	}
	// 元数据是嵌在 SOAP 里的 XML，地址须转义两层。
	if !strings.Contains(body, "a%2Bb&amp;amp;expires=42") {
		t.Errorf("元数据没有按嵌套 XML 转义：%s", body)
	}
}

// 所有候选路径都失败时，报告的是首选端点的错误，而不是最后一个候选的 404。
func TestFinalErrorKeepsPrimaryFault(t *testing.T) {
	serveDevice(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		if r.URL.Path == "/actual/control" {
			io.WriteString(w, fault)
		}
	})
	_, err := renderer(t).position(t.Context())
	if err == nil {
		t.Fatal("应返回错误")
	}
	for _, part := range []string{"所有控制端点均失败", "端点=" + deviceHost + "/actual/control", "HTTP=500，SOAP错误=718 Invalid & unsupported"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("错误缺少 %q：%v", part, err)
		}
	}
	if strings.Contains(err.Error(), "响应体为空") {
		t.Errorf("被候选路径的错误覆盖：%v", err)
	}
}

// 连不上设备时换路径没有帮助，只会拖长等待；路径或响应不对时才换。
func TestOnlyRejectedEndpointsFallBack(t *testing.T) {
	stall := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "20")
		w.WriteHeader(http.StatusOK)
		http.NewResponseController(w).Flush()
		hang(r)
	}
	for name, test := range map[string]struct {
		primary  http.HandlerFunc
		fallback bool
	}{
		"断开连接":   {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, false},
		"响应不完整":  {stall, false},
		"路径不存在":  {http.NotFound, true},
		"不是 XML": {func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "not XML") }, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var paths []string
				serveDevice(t, func(w http.ResponseWriter, r *http.Request) {
					paths = append(paths, r.URL.Path)
					if r.URL.Path == "/actual/control" {
						test.primary(w, r)
						return
					}
					soapOK(w, "Play", "")
				})
				err := renderer(t).play(t.Context(), false)
				if (err == nil) != test.fallback || (len(paths) > 1) != test.fallback || paths[0] != "/actual/control" {
					t.Fatalf("错误 = %v，请求路径 = %v", err, paths)
				}
			})
		})
	}
}

// 设备会关闭空闲连接，指令正好用上这条连接时不能失败。
func TestCommandSurvivesDroppedConnection(t *testing.T) {
	requests := 0
	serveDevice(t, func(w http.ResponseWriter, _ *http.Request) {
		requests++
		switch requests {
		case 1:
			soapOK(w, "Stop", "")
		case 2:
			panic(http.ErrAbortHandler)
		default:
			soapOK(w, "Play", "")
		}
	})
	d := renderer(t)
	if err := d.stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := d.play(t.Context(), false); err != nil {
		t.Fatal(err)
	}
}

// 用户取消后不能继续重发或换路径，否则旧命令会晚于新命令到达设备。
func TestCancelledCommandStopsImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		serveDevice(t, func(_ http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			hang(r)
		})
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)
		if err := renderer(t).play(ctx, true); !errors.Is(err, context.Canceled) || requests.Load() != 1 {
			t.Fatalf("错误 = %v，请求 %d 次", err, requests.Load())
		}
	})
}

func TestDeviceTimes(t *testing.T) {
	for value, want := range map[string]int{
		"0:03:25": 205, "00:03:25.500": 205, " 01:00:00 ": 3600, "100:00:00": 360000, "3:25": 205, "7": 7,
		"": -1, "NOT_IMPLEMENTED": -1, "0:60:00": -1, "0:00:60": -1, "-1:00:00": -1, "0:00:01.": -1, "1:2:3:4": -1,
		"4000000000:00:00": -1,
	} {
		got, ok := ParseTime(value)
		if ok != (want >= 0) || ok && got != want {
			t.Errorf("%q = %d, %v，应为 %d", value, got, ok, want)
		}
	}
}

func TestHostPlacement(t *testing.T) {
	flat := func(s string) netip.Prefix { return netip.MustParsePrefix(s + "/24") }
	addr := netip.MustParseAddr
	network := func(kind lan.Kind, s string) lan.Network {
		return lan.Network{Kind: kind, Addresses: []netip.Prefix{flat(s)}}
	}
	hosts := &Hosts{
		[]lan.Interface{
			{Name: "wlan0", Prefix: flat("192.168.1.34")},
			{Name: "rmnet0", Prefix: flat("10.252.176.209")},
			{Name: "tun0", Prefix: flat("172.19.0.1")},
			{Name: "eth0", Prefix: flat("192.168.2.5")},
			{Name: "ap0", Prefix: flat("192.168.43.1")},
			// 名字像热点但系统没有报告，不能标成热点。
			{Name: "ap1", Prefix: flat("10.135.149.198")},
		},
		lan.State{
			Networks: []lan.Network{
				network(lan.WiFi, "192.168.1.34"),
				network(lan.Ethernet, "192.168.2.5"),
				network(lan.Cellular, "10.252.176.209"),
				network(lan.VPN, "172.19.0.1"),
			},
			Hotspots: []string{"ap0"},
		},
	}
	const udn = "uuid:42e9cb30"
	own := func(lebo bool, kind lan.Kind, rank int) Placement {
		return Placement{OnThisHost: true, LeboBridge: lebo, Network: kind, Group: udn, Rank: rank}
	}
	for location, want := range map[string]Placement{
		"http://192.168.1.34:38521/":          own(true, lan.WiFi, 0),
		"http://192.168.2.5:38521/":           own(true, lan.Ethernet, 0),
		"http://192.168.43.1:38521/":          own(true, lan.Hotspot, 1),
		"http://10.135.149.198:2002/":         own(false, "", 2),
		"http://10.252.176.209:38521/":        own(true, lan.Cellular, 3),
		"http://172.19.0.1:38521/":            own(true, lan.VPN, 4),
		"http://127.0.0.1:38521/d.xml":        own(true, "", 2),
		"http://[::ffff:192.168.1.34]:38521/": own(true, lan.WiFi, 0),
		"http://192.168.1.80:38521/desc.xml":  {Rank: 2},
		"http://localhost:38521/":             {Rank: 2},
		"not a url":                           {Rank: 2},
	} {
		if got := hosts.Place(&Device{Location: location, UDN: udn}); got != want {
			t.Errorf("%s：%+v，应为 %+v", location, got, want)
		}
	}
	// 别的机器上的设备按收到回应的本机网卡查类型，不按设备地址的网段推算。
	for via, want := range map[string]lan.Kind{"192.168.43.1": lan.Hotspot, "10.252.176.209": lan.Cellular, "10.135.149.198": "", "10.252.1.1": ""} {
		if got := hosts.Via(&Device{via: addr(via)}); got != want {
			t.Errorf("%s 的网络类型 = %q，应为 %q", via, got, want)
		}
	}
	if hosts.Via(&Device{}) != "" {
		t.Error("手动输入的设备不应有网络类型")
	}
}

func at(current, total int) position { return position{current: &current, total: total} }

func snapshotOf(t *testing.T, p *playback) (current, total int, playing bool) {
	t.Helper()
	s, ok := p.timeline.Snapshot()
	if !ok {
		t.Fatal("没有播放快照")
	}
	return s.Progress.Current, s.Progress.Total, s.Playing
}

// 设备换媒体后先上报新 URI 和上一首的进度，不能当作新歌进度，否则会再次触发自动切歌。
func TestStaleProgressIsIgnoredAfterSwitching(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const uri = "https://cdn.example/b.mp4"
		var p playback
		p.start("https://cdn.example/a.mp4", 0)
		old, _ := p.queryRevision()
		time.Sleep(oldProgressWindow)
		p.report(old, at(255, 256))
		p.timeline.Freeze()

		p.beginSong()
		if _, ok := p.queryRevision(); ok {
			t.Fatal("新歌起播前不应查询进度")
		}
		p.start(uri, 0)
		revision, _ := p.queryRevision()
		time.Sleep(750 * time.Millisecond)
		stale := at(108, 256)
		stale.uri = uri
		p.report(revision, stale)
		p.report(old, at(0, 999))
		if current, total, _ := snapshotOf(t, &p); current > 1 || total != 0 {
			t.Fatalf("采用了上一首的进度：%d/%d", current, total)
		}
		time.Sleep(time.Second)
		p.report(revision, at(0, 282))
		if current, total, _ := snapshotOf(t, &p); current != 0 || total != 282 {
			t.Fatalf("进度 = %d/%d", current, total)
		}
	})
}

func TestSwitchingFreezesLocalTimeUntilNewPlayback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const uri = "https://cdn.example/video.mp4"
		var p playback
		p.start(uri, 0)
		revision, _ := p.queryRevision()
		p.report(revision, at(0, 180))
		p.report(revision, at(178, 180))
		p.timeline.Freeze()
		time.Sleep(10 * time.Second)
		if current, _, playing := snapshotOf(t, &p); current != 178 || !playing {
			t.Fatalf("冻结后进度 = %d，播放 = %v", current, playing)
		}
		// 设备回包仍能校准位置，但不能重新启动本地累加。
		p.report(revision, at(179, 180))
		time.Sleep(time.Second)
		if current, _, _ := snapshotOf(t, &p); current != 179 {
			t.Fatalf("校准后进度 = %d", current)
		}
		p.beginSong()
		p.start(uri, 0)
		revision, _ = p.queryRevision()
		time.Sleep(oldProgressWindow / 2)
		p.report(revision, at(179, 180))
		if current, _, _ := snapshotOf(t, &p); current != 1 {
			t.Fatalf("保护期内进度 = %d", current)
		}
		p.report(revision, at(0, 240))
		time.Sleep(2 * time.Second)
		if current, _, playing := snapshotOf(t, &p); current != 2 || !playing {
			t.Fatalf("新歌进度 = %d，播放 = %v", current, playing)
		}
	})
}

// 用电视遥控器暂停时设备只是不再推进位置，须据此识别暂停和恢复。
func TestPauseOnTheDeviceIsDetectedFromPosition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p playback
		p.start("https://cdn.example/video.mp4", 0)
		revision, _ := p.queryRevision()
		var changes []bool
		for _, current := range []int{1, 2, 2, 2, 2, 2, 3} {
			time.Sleep(time.Second)
			if p.report(revision, at(current, 100)) {
				_, _, playing := snapshotOf(t, &p)
				changes = append(changes, playing)
			}
		}
		if !slices.Equal(changes, []bool{false, true}) {
			t.Fatalf("播放状态变化 = %v", changes)
		}
	})
}
