package diagnostics

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"karamas/core/settings"
	"karamas/core/xmltree"
)

// 设备描述决定实际请求地址，URLBase 和相对路径都要按设备声明解析。
func TestServiceEndpointsFollowURLBase(t *testing.T) {
	response := &Response{
		URL: "http://192.168.1.2/description/root.xml",
		Raw: `<root xmlns="urn:schemas-upnp-org:device-1-0"><URLBase>http://192.168.1.2:1234/upnp/</URLBase><device><friendlyName>电视</friendlyName>` +
			`<serviceList><service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><serviceId>transport</serviceId>` +
			`<SCPDURL>service.xml</SCPDURL><controlURL>/control</controlURL></service></serviceList></device></root>`,
	}
	services, err := parseDevice(response)
	if err != nil {
		t.Fatal(err)
	}
	if response.Fields["friendlyName"] != "电视" {
		t.Errorf("字段 = %v", response.Fields)
	}
	want := Service{
		ServiceType: "urn:schemas-upnp-org:service:AVTransport:1", ServiceID: "transport",
		SCPDURL: "http://192.168.1.2:1234/upnp/service.xml", ControlURL: "http://192.168.1.2:1234/control",
	}
	if len(services) != 1 || services[0] != want {
		t.Errorf("服务 = %+v", services)
	}
}

// fakeTV 只有 AVTransport 和 RenderingControl 的设备，播放进度随查询推进。
type fakeTV struct {
	mu      sync.Mutex
	state   string
	seconds int
	actions []string
	uri     string
}

const scpd = `<scpd><actionList><action><name>GetVolume</name><argumentList>` +
	`<argument><name>InstanceID</name><direction>in</direction></argument>` +
	`<argument><name>Channel</name><direction>in</direction></argument>` +
	`<argument><name>CurrentVolume</name><direction>out</direction></argument></argumentList></action></actionList>` +
	`<serviceStateTable><stateVariable><name>Volume</name><allowedValueRange><minimum>0</minimum><maximum>100</maximum></allowedValueRange></stateVariable></serviceStateTable></scpd>`

func (tv *fakeTV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/device.xml":
		io.WriteString(w, `<root><device><friendlyName>电视</friendlyName><serviceList>`)
		for _, kind := range []string{"AVTransport", "RenderingControl"} {
			fmt.Fprintf(w, `<service><serviceType>urn:schemas-upnp-org:service:%s:1</serviceType><serviceId>%[1]s</serviceId><SCPDURL>scpd.xml</SCPDURL><controlURL>control</controlURL></service>`, kind)
		}
		io.WriteString(w, `</serviceList></device></root>`)
		return
	case "/scpd.xml":
		io.WriteString(w, scpd)
		return
	case "/video.mp4":
		io.WriteString(w, "media")
		return
	}
	body, _ := io.ReadAll(r.Body)
	root, err := xmltree.Parse(body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	call := root.Child("Body").Children[0]
	tv.mu.Lock()
	defer tv.mu.Unlock()
	tv.actions = append(tv.actions, call.Name())
	fields := ""
	switch call.Name() {
	case "SetAVTransportURI":
		tv.uri = call.Child("CurrentURI").Text()
	case "Play":
		tv.state = "PLAYING"
	case "Pause":
		tv.state = "PAUSED_PLAYBACK"
	case "Stop":
		tv.state = "STOPPED"
	case "GetTransportInfo":
		fields = "<CurrentTransportState>" + tv.state + "</CurrentTransportState>"
	case "GetPositionInfo":
		tv.seconds++
		fields = fmt.Sprintf("<RelTime>0:00:%02d</RelTime>", tv.seconds)
	case "GetVolume":
		fields = "<CurrentVolume>37</CurrentVolume>"
	case "GetMute":
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `<Envelope><Body><Fault><faultcode>s:Client</faultcode><detail><UPnPError><errorCode>401</errorCode><errorDescription>Invalid Action</errorDescription></UPnPError></detail></Fault></Body></Envelope>`)
		return
	}
	fmt.Fprintf(w, `<Envelope><Body><%sResponse>%s</%[1]sResponse></Body></Envelope>`, call.Name(), fields)
}

func startTV(t *testing.T) (*fakeTV, string) {
	t.Helper()
	tv := &fakeTV{state: "NO_MEDIA_PRESENT"}
	server := httptest.NewServer(tv)
	t.Cleanup(server.Close)
	return tv, server.URL
}

// 每一项都要给出结果：设备没有的服务、拒绝的动作和依赖前一步的项目不能中断后面的测试，结束时停止播放。
func TestFunctionsReportEveryItemAndStopPlayback(t *testing.T) {
	tv, address := startTV(t)
	tester := NewTester(address+"/device.xml", &settings.DLNA{})
	defer tester.Close()
	var got []string
	err := tester.TestFunctions(t.Context(), address+"/video.mp4", func(c FunctionCheck) {
		if c.State != Running {
			got = append(got, fmt.Sprintf("%s %s", c.Title, c.State))
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"设备信息 passed", "媒体协议 undeclared", "播放状态 passed", "媒体信息 passed", "设备能力 passed", "播放设置 passed", "可用动作 passed",
		"播放前停止 passed", "设置媒体 passed", "播放 passed", "播放状态确认 passed", "播放进度确认 passed",
		"暂停 passed", "暂停状态确认 passed", "继续 passed", "继续状态确认 passed", "定位 passed", "读取进度 passed",
		"读取音量 passed", "设置音量 passed", "读取静音 failed", "设置静音 skipped", "停止 passed", "停止状态确认 passed",
	}
	if !slices.Equal(got, want) {
		t.Errorf("结果：\n%s\n应为：\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if strings.Contains(tv.uri, "video.mp4") || !strings.HasPrefix(tv.uri, "http://127.0.0.1:") {
		t.Errorf("设备应从本机代理取流：%s", tv.uri)
	}
}

func TestCancelledFunctionTestStillStopsPlayback(t *testing.T) {
	tv, address := startTV(t)
	tester := NewTester(address+"/device.xml", &settings.DLNA{})
	defer tester.Close()
	ctx, cancel := context.WithCancel(t.Context())
	err := tester.TestFunctions(ctx, address+"/video.mp4", func(c FunctionCheck) {
		if c.Title == "暂停" {
			cancel()
		}
	})
	if err != context.Canceled {
		t.Errorf("err = %v", err)
	}
	if last := tv.actions[len(tv.actions)-1]; last != "Stop" {
		t.Errorf("最后的动作是 %s", last)
	}
}

// 只允许调用设备声明的查询动作，记录的内容须与实际请求一致。
func TestQueryFollowsDeclaration(t *testing.T) {
	_, address := startTV(t)
	location := address + "/device.xml"
	response, err := Query(t.Context(), location, "RenderingControl", "GetVolume", map[string]string{"InstanceID": "0", "Channel": "Master"})
	if err != nil {
		t.Fatal(err)
	}
	if response.Fields["CurrentVolume"] != "37" || !strings.Contains(response.Request, "<InstanceID>0</InstanceID><Channel>Master</Channel>") {
		t.Errorf("响应 = %+v", response)
	}
	for action, args := range map[string]map[string]string{
		"SetVolume": nil,
		"GetVolume": {"InstanceID": "0", "Other": "1"},
	} {
		if _, err := Query(t.Context(), location, "RenderingControl", action, args); err == nil {
			t.Errorf("%s %v 应被拒绝", action, args)
		}
	}
}
