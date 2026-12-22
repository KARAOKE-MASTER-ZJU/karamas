package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"karamas/core/lan"
	"karamas/core/media/hls"
	"karamas/core/media/session"
	"karamas/core/model"
	"karamas/core/settings"
	"karamas/core/upstream"
)

var device = netip.MustParseAddr("192.0.2.10")

func newServer() *Server { return &Server{device: device, Sessions: session.New()} }

func (s *Server) request(method, path, peer string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.RemoteAddr = peer
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func (s *Server) path(resource string) string { return "/" + s.Sessions.ProxyPath(resource) }

var methods = []string{http.MethodGet, http.MethodHead, http.MethodOptions}

// 令牌与设备地址共同保护入口，转发请求头不能作为设备身份。
func TestAccessRequiresDeviceAndToken(t *testing.T) {
	s := newServer()
	const resource = "__ktv_media/1.mp4"
	for _, method := range methods {
		for _, peer := range []string{"", "192.0.2.20:50000", "127.0.0.1:50000"} {
			for _, path := range []string{s.path(resource), s.path("https://example.invalid/segment.ts")} {
				if got := s.request(method, path, peer, "X-Forwarded-For", "192.0.2.10", "Forwarded", "for=192.0.2.10"); got.Code != http.StatusForbidden {
					t.Errorf("%s %s 来源 %q：状态 = %d", method, path, peer, got.Code)
				}
			}
		}
		for _, path := range []string{"/" + resource, "/wrong-token/" + resource} {
			if got := s.request(method, path, "192.0.2.10:50000"); got.Code != http.StatusForbidden {
				t.Errorf("%s %s：状态 = %d", method, path, got.Code)
			}
		}
		if got := s.request(method, s.path(resource), "192.0.2.10:50000", "X-Forwarded-For", "192.0.2.20"); got.Code != http.StatusGone {
			t.Errorf("%s 连接设备：状态 = %d", method, got.Code)
		}
	}

	// 关闭限制后其他设备也能取流，但仍需令牌。
	s.Settings = settings.NewDLNA()
	if got := s.request("GET", s.path(resource), "192.0.2.20:1"); got.Code != http.StatusForbidden {
		t.Errorf("默认应限制设备：状态 = %d", got.Code)
	}
	s.Settings.SetDeviceOnly(false)
	if got := s.request("GET", s.path(resource), "192.0.2.20:1"); got.Code != http.StatusGone {
		t.Errorf("关闭限制后：状态 = %d", got.Code)
	}
	if got := s.request("GET", "/wrong-token/"+resource, "192.0.2.20:1"); got.Code != http.StatusForbidden {
		t.Errorf("关闭限制后令牌错误：状态 = %d", got.Code)
	}
}

// 被来源检查拦下的请求不能算设备取到了媒体，否则连不到本机的提示会漏报。
func TestOnlyAdmittedRequestsCountAsFetched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServer()
		s.Sessions.Fetch.Begin()
		s.Sessions.Fetch.Confirm()
		time.Sleep(time.Hour)
		for _, peer := range []string{"192.0.2.20:50000", "192.0.2.10:50000"} {
			s.request("GET", s.path("__ktv_media/1.mp4"), peer)
			if got, want := s.Sessions.Fetch.Unfetched(), strings.HasPrefix(peer, "192.0.2.20"); got != want {
				t.Errorf("来源 %s 访问后 Unfetched = %t", peer, got)
			}
		}
	})
}

// 连接设备在本机时，只放行同网段第一个带正确令牌的设备；令牌不对的来源不能抢先占位。
func TestForwarderAdmitsFirstTokenedPeer(t *testing.T) {
	interfaces := []lan.Interface{{Name: "lo", Prefix: netip.MustParsePrefix("127.0.0.1/8")}, {Name: "eth0", Prefix: netip.MustParsePrefix("192.0.2.10/24")}}
	for _, address := range []string{"127.0.0.1", "192.0.2.99"} {
		if newForwardPeer(interfaces, netip.MustParseAddr(address)) != nil {
			t.Errorf("%s 不应启用转发放行", address)
		}
	}
	s := newServer()
	s.forward = newForwardPeer(interfaces, device)
	good := s.path("__ktv_media/1.mp4")
	for _, c := range []struct {
		path, peer string
		status     int
	}{
		{"/wrong-token/__ktv_media/1.mp4", "192.0.2.30:1", http.StatusForbidden},
		{good, "198.51.100.7:1", http.StatusForbidden},
		{good, "192.0.2.20:1", http.StatusGone},
		{good, "192.0.2.20:2", http.StatusGone},
		{good, "192.0.2.30:1", http.StatusForbidden},
		{good, "192.0.2.10:1", http.StatusGone},
	} {
		if got := s.request("GET", c.path, c.peer); got.Code != c.status {
			t.Errorf("来源 %s：状态 = %d，应为 %d", c.peer, got.Code, c.status)
		}
	}
}

func TestObsoleteSessionIsGone(t *testing.T) {
	s := newServer()
	activate := func(format model.Format) *session.Session {
		return s.Sessions.Activate(session.Request{Song: "https://example.invalid/song", Preferred: model.Choice{Quality: model.P720, Format: format}})
	}
	old := activate(model.HLS)
	current := activate(model.MP4)
	generation := old.Generation()
	for _, method := range methods {
		for _, path := range []string{old.Path(), fmt.Sprintf("__ktv_media/%d.mp4", generation), fmt.Sprintf("__ktv_media/%d/video.mp4", generation)} {
			if got := s.request(method, s.path(path), "192.0.2.10:1"); got.Code != http.StatusGone {
				t.Errorf("%s %s：状态 = %d", method, path, got.Code)
			}
		}
	}
	got := s.request("OPTIONS", s.path(current.Path()), "192.0.2.10:1")
	if got.Code != http.StatusNoContent || got.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("预检：状态 = %d，响应头 = %v", got.Code, got.Header())
	}
}

func TestLogFieldDropsControlCharacters(t *testing.T) {
	if got := logField("a\r\nb\x1b[31m" + strings.Repeat("歌", 300)); strings.ContainsAny(got, "\r\n\x1b") || len([]rune(got)) != 200 {
		t.Errorf("got = %q", got)
	}
}

func TestNearestAddress(t *testing.T) {
	interfaces := []lan.Interface{
		{Prefix: netip.MustParsePrefix("127.0.0.1/8")},
		{Prefix: netip.MustParsePrefix("10.0.0.5/8")},
		{Prefix: netip.MustParsePrefix("fe80::1/64")},
		{Prefix: netip.MustParsePrefix("192.168.1.20/24")},
		{Prefix: netip.MustParsePrefix("192.168.9.20/24")},
	}
	for target, want := range map[string]string{"192.168.1.8": "192.168.1.20", "192.168.8.8": "192.168.9.20", "10.9.9.9": "10.0.0.5", "172.16.0.9": "192.168.1.20", "127.0.0.1": "127.0.0.1"} {
		if got := nearestAddress(interfaces, netip.MustParseAddr(target)); got.String() != want {
			t.Errorf("%s → %s，应为 %s", target, got, want)
		}
	}
	if got := nearestAddress(nil, device); got != loopback {
		t.Errorf("没有网卡时 got = %s", got)
	}
}

func TestParseRange(t *testing.T) {
	for _, c := range []struct {
		value  string
		size   int64
		want   upstream.Range
		status int
	}{
		{"bytes=0-0", 10, upstream.Range{Start: 0, End: 1}, 206},
		{"bytes=3-", 10, upstream.Range{Start: 3, End: 10}, 206},
		{"bytes=-3", 10, upstream.Range{Start: 7, End: 10}, 206},
		{"bytes=-30", 10, upstream.Range{Start: 0, End: 10}, 206},
		{"bytes=7-100", 10, upstream.Range{Start: 7, End: 10}, 206},
		{"bytes=7-18446744073709551615", 10, upstream.Range{Start: 7, End: 10}, 206},
	} {
		if got, status := parseRange(c.value, c.size); got != c.want || status != c.status {
			t.Errorf("%s：got = %v, status = %d", c.value, got, status)
		}
	}
	for _, value := range []string{"bytes=10-", "bytes=-0", "bytes=20-30"} {
		if _, status := parseRange(value, 10); status != 416 {
			t.Errorf("%s：status = %d", value, status)
		}
	}
	if _, status := parseRange("bytes=0-", 0); status != 416 {
		t.Errorf("空文件：status = %d", status)
	}
	for _, value := range []string{"", "bytes=5-2", "bytes=-", "bytes=+2-4", "bytes=0-2,5-8", "items=0-1", "0-1", "bytes=18446744073709551616-"} {
		if _, status := parseRange(value, 10); status != 200 {
			t.Errorf("%q：status = %d", value, status)
		}
	}
}

func content(data []byte) *session.Content {
	return &session.Content{MIME: "video/mp4", Size: int64(len(data)), ReadAt: func(ctx context.Context, p []byte, offset int64) error {
		copy(p, data[offset:])
		return ctx.Err()
	}}
}

// Range 的响应字节是播放器契约，多读或漏读都会破坏定位。
func TestContentRanges(t *testing.T) {
	data := make([]byte, 5*maxChunk/2+77)
	for i := range data {
		data[i] = byte(i % 251)
	}
	const etag = `"ktv-42"`
	size := len(data)
	for _, c := range []struct {
		name    string
		method  string
		headers []string
		status  int
		rng     string
		body    []byte
	}{
		{"完整", "GET", nil, 200, "", data},
		{"定位", "GET", []string{"Range", "bytes=130000-"}, 206, fmt.Sprintf("bytes 130000-%d/%d", size-1, size), data[130000:]},
		{"开头几字节", "GET", []string{"Range", "bytes=3-12"}, 206, fmt.Sprintf("bytes 3-12/%d", size), data[3:13]},
		{"越界", "GET", []string{"Range", fmt.Sprintf("bytes=%d-", size)}, 416, fmt.Sprintf("bytes */%d", size), nil},
		{"旧文件的 If-Range", "GET", []string{"Range", "bytes=3-12", "If-Range", `"old"`}, 200, "", data},
		{"匹配的 If-Range", "GET", []string{"Range", "bytes=3-12", "If-Range", etag}, 206, fmt.Sprintf("bytes 3-12/%d", size), data[3:13]},
		{"未变化", "GET", []string{"If-None-Match", `W/"x", W/` + etag}, 304, "", nil},
		{"探测", "HEAD", []string{"Range", "bytes=0-9"}, 200, "", nil},
	} {
		r := httptest.NewRequest(c.method, "/", nil)
		for i := 0; i < len(c.headers); i += 2 {
			r.Header.Set(c.headers[i], c.headers[i+1])
		}
		w := httptest.NewRecorder()
		if err := serveContent(w, r, etag, content(data)); err != nil {
			t.Fatalf("%s：%v", c.name, err)
		}
		if w.Code != c.status || w.Header().Get("Content-Range") != c.rng || !bytes.Equal(w.Body.Bytes(), c.body) {
			t.Errorf("%s：状态 = %d, Content-Range = %q, 长度 = %d", c.name, w.Code, w.Header().Get("Content-Range"), w.Body.Len())
		}
		if c.status == 200 && w.Header().Get("Content-Length") != fmt.Sprint(size) {
			t.Errorf("%s：Content-Length = %q", c.name, w.Header().Get("Content-Length"))
		}
	}
}

// 首段读取失败时还能返回错误状态；已经开始输出就只能断开，不能让设备以为内容完整。
func TestContentFailures(t *testing.T) {
	data := make([]byte, 3*firstChunk)
	broken := errors.New("上游中断")
	for _, failAt := range []int64{0, firstChunk} {
		c := content(data)
		read := c.ReadAt
		c.ReadAt = func(ctx context.Context, p []byte, offset int64) error {
			if offset >= failAt {
				return broken
			}
			return read(ctx, p, offset)
		}
		w := httptest.NewRecorder()
		err := serveContent(w, httptest.NewRequest("GET", "/", nil), `"e"`, c)
		_, started := errors.AsType[startedError](err)
		if !errors.Is(err, broken) && !started || started != (failAt > 0) || started != (w.Body.Len() > 0) {
			t.Errorf("从 %d 起失败：err = %v, started = %t, 已输出 %d", failAt, err, started, w.Body.Len())
		}
	}
}

// 转发保留 Range 和上游状态，不泄露 Cookie；换歌时正在转发的响应随之中断。
func TestRemoteKeepsRangeAndStopsWithSession(t *testing.T) {
	blocked := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/live" {
			io.WriteString(w, "FLV")
			http.NewResponseController(w).Flush()
			<-r.Context().Done()
			close(blocked)
			return
		}
		for name, want := range map[string]string{
			"Range": "bytes=4-7", "If-Range": `"track"`, "Referer": "https://www.bilibili.com/", "User-Agent": "Mozilla/5.0", "Accept-Encoding": "identity",
		} {
			if got := r.Header.Get(name); got != want {
				t.Errorf("%s = %q，应为 %q", name, got, want)
			}
		}
		w.Header().Set("Content-Range", "bytes 4-7/12")
		w.Header().Set("Set-Cookie", "private=value")
		w.WriteHeader(http.StatusPartialContent)
		if r.Method == http.MethodGet {
			io.WriteString(w, "data")
		}
	}))
	defer origin.Close()
	for method, body := range map[string]string{"GET": "data", "HEAD": ""} {
		r := httptest.NewRequest(method, "/", nil)
		r.Header.Set("Range", "bytes=4-7")
		r.Header.Set("If-Range", `"track"`)
		w := httptest.NewRecorder()
		if err := serveRemote(w, r, &session.Remote{URL: origin.URL + "/track", Referer: upstream.Referer(origin.URL)}); err != nil {
			t.Fatal(err)
		}
		if w.Code != http.StatusPartialContent || w.Header().Get("Content-Range") != "bytes 4-7/12" || w.Header().Get("Set-Cookie") != "" || w.Body.String() != body {
			t.Errorf("%s：状态 = %d，响应头 = %v，正文 = %q", method, w.Code, w.Header(), w.Body)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	reader, writer := io.Pipe()
	result := make(chan error, 1)
	go func() {
		w := &pipeResponse{ResponseRecorder: httptest.NewRecorder(), w: writer}
		result <- serveRemote(w, httptest.NewRequestWithContext(ctx, "GET", "/", nil), &session.Remote{URL: origin.URL + "/live"})
	}()
	head := make([]byte, 3)
	if _, err := io.ReadFull(reader, head); err != nil || string(head) != "FLV" {
		t.Fatalf("直播应立即送出：%q, %v", head, err)
	}
	cancel()
	if _, started := errors.AsType[startedError](<-result); !started {
		t.Error("已开始输出的响应应以中断结束")
	}
	<-blocked
}

type pipeResponse struct {
	*httptest.ResponseRecorder
	w io.Writer
}

func (p *pipeResponse) Write(b []byte) (int, error) { return p.w.Write(b) }

// 端口被占用时改用系统分配的端口，两个服务的地址互不通用。
func TestStartFallsBackWhenPortIsTaken(t *testing.T) {
	first, err := StartDiagnostic(loopback, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := start(loopback, nil, first.Port)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if first.Port == second.Port {
		t.Fatalf("端口相同：%d", first.Port)
	}
	s := second.Sessions.Activate(session.Request{Song: "song"})
	for server, want := range map[*Server]int{first: http.StatusForbidden, second: http.StatusNoContent} {
		url := fmt.Sprintf("http://127.0.0.1:%d/%s", server.Port, second.Sessions.ProxyPath(s.Path()))
		r, _ := http.NewRequest("OPTIONS", url, nil)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("端口 %d：状态 = %d，应为 %d", server.Port, resp.StatusCode, want)
		}
	}
}

// 调整声音偏移的 TS：单个分片按任意范围读取，或拼成一个文件读取，字节都要与完整输出一致。
func TestDelayedTSRangesMatchFullOutput(t *testing.T) {
	// 取自实际分片的 PAT、PMT、音频和视频包头。
	var segment []byte
	for _, header := range []string{
		"474000100000b00d0001c100000001f0002ab104b2",
		"475000100002b0170001c10000e100f0001be100f0000fe101f0002f44b99b",
		"474101300140000001c00182808005210007d861",
		"4741003007500000fc317e00000001e0000080c00a3100092905110007f0c5",
	} {
		packet, err := hex.DecodeString(header)
		if err != nil {
			t.Fatal(err)
		}
		segment = append(segment, append(packet, bytes.Repeat([]byte{0xff}, hls.PacketSize-len(packet))...)...)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/song.m3u8" {
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:5\n#EXTINF:5,\n0.ts\n#EXTINF:5,\n1.ts\n#EXT-X-ENDLIST\n")
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(segment))
	}))
	defer origin.Close()

	s := newServer()
	if err := s.Sessions.SetAudioDelay(500); err != nil {
		t.Fatal(err)
	}
	play := func(format model.Format) *session.Session {
		current := s.Sessions.Activate(session.Request{
			Song: origin.URL + "/song.m3u8", Preferred: model.Choice{Quality: model.P720, Format: format}, Allowed: []model.Format{format},
		})
		if _, err := current.Prepare(t.Context()); err != nil {
			t.Fatal(err)
		}
		if delay, ok := current.AudioDelay(); !ok || delay != 500 {
			t.Fatalf("%s：声音偏移 = %d, %t", format, delay, ok)
		}
		return current
	}
	get := func(path, byteRange string) *httptest.ResponseRecorder {
		if byteRange == "" {
			return s.request("GET", path, "192.0.2.10:1")
		}
		return s.request("GET", path, "192.0.2.10:1", "Range", byteRange)
	}

	current := play(model.HLS)
	playlist := get(s.path(current.Path()), "")
	if playlist.Code != http.StatusOK || playlist.Header().Get("Content-Type") != session.MIMEHLS {
		t.Fatalf("清单：状态 = %d，响应头 = %v", playlist.Code, playlist.Header())
	}
	var names []string
	for line := range strings.Lines(playlist.Body.String()) {
		if line = strings.TrimSpace(line); line != "" && line[0] != '#' {
			names = append(names, line)
		}
	}
	if len(names) != 2 || strings.Contains(playlist.Body.String(), origin.URL) {
		t.Fatalf("清单 = %s", playlist.Body)
	}
	path := s.path(strings.Replace(current.Path(), "master.m3u8", names[1], 1))
	full := get(path, "").Body.Bytes()
	if len(full) != len(segment) || bytes.Equal(full, segment) {
		t.Fatalf("分片没有改写或长度变化：%d", len(full))
	}
	for start := 0; start < len(full); start += 97 {
		end := min(start+230, len(full))
		got := get(path, fmt.Sprintf("bytes=%d-%d", start, end-1))
		if got.Code != http.StatusPartialContent || !bytes.Equal(got.Body.Bytes(), full[start:end]) {
			t.Fatalf("范围 [%d, %d)：状态 = %d", start, end, got.Code)
		}
	}
	if got := get(path, fmt.Sprintf("bytes=%d-", len(full))); got.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("越界：状态 = %d", got.Code)
	}
	if got := s.Sessions.Durations.Get(origin.URL + "/song.m3u8"); got != 10 {
		t.Errorf("时长 = %d", got)
	}

	joined := get(s.path(play(model.TS).Path()), "")
	if joined.Header().Get("Content-Type") != "video/mp2t" || !bytes.Equal(joined.Body.Bytes(), append(bytes.Clone(full), full...)) {
		t.Errorf("拼接后的文件与逐片输出不一致：长度 = %d", joined.Body.Len())
	}
	if got := get(s.path("__ktv_media/"+fmt.Sprint(s.Sessions.Current().Generation())+"/other"), ""); got.Code != http.StatusNotFound {
		t.Errorf("其他路径：状态 = %d", got.Code)
	}
}
