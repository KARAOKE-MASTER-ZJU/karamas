package sources

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"karamas/core/model"
	"karamas/core/upstream"
)

// serve 让本包的上游请求都落到 handler，不访问真实网络。
func serve(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	transport := upstream.Client.Transport
	upstream.Client.Transport = httptest.NewTestServer(t, handler).Client().Transport
	t.Cleanup(func() { upstream.Client.Transport = transport })
}

func mustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func toJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const vodPlaylist = "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:9.6,\na.ts\n#EXTINF:5,\nb.ts\n#EXT-X-ENDLIST\n"

// 直播识别只能等数据头，不能等待流结束；HLS 和错误响应也不依赖地址后缀。
func TestResolveHTTPByContent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		serve(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/channel.mp4":
				w.Header().Set("Content-Type", "video/mp4")
				io.WriteString(w, "FLV")
				w.(http.Flusher).Flush()
				time.Sleep(time.Second)
				io.WriteString(w, "\x01\x05\x00\x00\x00\x09")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			case "/playlist":
				io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n")
			case "/bom":
				io.WriteString(w, "\ufeff"+vodPlaylist)
			case "/file":
				io.WriteString(w, "\x00\x00\x00\x18ftypisom")
			default:
				http.NotFound(w, r)
			}
		})
		resolve := func(path string) (*HTTPMedia, error) {
			return ResolveHTTP(t.Context(), "http://media.example"+path, model.P720)
		}
		if media, err := resolve("/channel.mp4"); err != nil || media.Container != FLV || media.Size != 0 {
			t.Errorf("FLV 直播：%+v，%v", media, err)
		}
		if media, err := resolve("/playlist"); err != nil || media.Live == nil || media.Live.DASH {
			t.Errorf("HLS 直播：%+v，%v", media, err)
		}
		if media, err := resolve("/bom"); err != nil || media.VOD == nil || media.VOD.Seconds() == 0 {
			t.Errorf("带 BOM 的点播清单：%+v，%v", media, err)
		}
		if media, err := resolve("/file"); err != nil || media.Container != MP4 {
			t.Errorf("MP4：%+v，%v", media, err)
		}
		if status, ok := errors.AsType[*upstream.StatusError](func() error { _, err := resolve("/missing.flv"); return err }()); !ok || status.Code != 404 {
			t.Errorf("缺失的文件没有返回 404：%v", status)
		}
	})
}

// 多档清单里有一档失效时，其余档位仍要列出，并从低到高排列。
func TestHTTPQualitiesSkipBrokenVariants(t *testing.T) {
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master":
			io.WriteString(w, "#EXTM3U\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=3000000,RESOLUTION=1920x1080\nhigh.m3u8\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720\nbroken.m3u8\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=1000000,RESOLUTION=854x480\nlow.m3u8\n")
		case "/high.m3u8", "/low.m3u8":
			io.WriteString(w, vodPlaylist)
		default:
			http.NotFound(w, r)
		}
	})
	items, err := Qualities(t.Context(), "https://media.example/master")
	if err != nil {
		t.Fatal(err)
	}
	formats := []model.Format{model.TS, model.HLS}
	want := []model.MediaQuality{
		{QN: uint32(model.P480), Label: "480P", Formats: formats},
		{QN: uint32(model.P1080), Label: "1080P", Formats: formats},
	}
	if toJSON(t, items) != toJSON(t, want) {
		t.Errorf("得到 %s", toJSON(t, items))
	}
}

// 同样的播放配置应适用于任意域名和路径，源地址按页面地址解析。
func TestLivePageConfigWorksOnAnyDomain(t *testing.T) {
	for _, address := range []string{"https://unregistered.example/watch/channel", "http://localhost:18080/custom/room"} {
		page := mustParse(t, address)
		source, err := liveSource(page, map[string]any{"isLive": true, "urls": "../stream/index.m3u8?sig=test"})
		if err != nil || source.DASH || source.Manifest.String() != page.JoinPath("../../stream/index.m3u8").String()+"?sig=test" {
			t.Errorf("%s：%+v，%v", address, source, err)
		}
		key := "00112233445566778899aabbccddeeff"
		source, err = liveSource(page, map[string]any{"slug": "channel", "sourceType": "dash", "keys": map[string]any{key: key}})
		if err != nil || !source.DASH || len(source.Keys) != 1 || source.Manifest.String() != upstream.Origin(page)+"room/channel/index.mpd" {
			t.Errorf("%s：%+v，%v", address, source, err)
		}
	}
	page := mustParse(t, "https://example.test/room")
	for _, config := range []map[string]any{
		{"isLive": false, "urls": "live.m3u8"},
		{"sourceType": "hls", "slug": "a", "keyUrl": "/key"},
		{"sourceType": "dash", "slug": "a", "keys": map[string]any{"00": "11"}},
	} {
		if source, err := liveSource(page, config); err == nil {
			t.Errorf("%v 不应可用：%+v", config, source)
		}
	}
}

// 页面配置可能跨多个 RSC 字符串传输，解析不应依赖模块号或脚本文件名。
func TestLivePageConfigSpansChunks(t *testing.T) {
	config := `5:["$","$Lc",null,{"urls":{"720p":"low.m3u8","1080p":"/live.m3u8?a=1&b=2"},"isLive":true}]` + "\n"
	var html strings.Builder
	for _, chunk := range []string{config[:35], config[35:]} {
		fmt.Fprintf(&html, "<script>self.__next_f.push(%s)</script>", toJSON(t, []any{1, chunk}))
	}
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "https://moved.example/room", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, html.String())
	})
	media, err := ResolveHTTP(t.Context(), "https://page.example/old", model.P720)
	if err != nil {
		t.Fatal(err)
	}
	if source := media.Live; source.Manifest.String() != "https://moved.example/live.m3u8?a=1&b=2" || source.Referer != "https://moved.example/" {
		t.Errorf("得到 %s，来源页 %s", source.Manifest, source.Referer)
	}
	// 设备读不了网页，直连模式也要交给本机解析，与地址后缀无关。
	for _, song := range []string{"https://page.example/old", "https://page.example/room.m3u8"} {
		if media, err := ResolveDirect(t.Context(), song, model.Choice{Quality: model.P720}, model.DirectMode(true)); err != ErrLivePage {
			t.Errorf("%s：得到 %+v，%v", song, media, err)
		}
	}
}

func TestAcFunLinks(t *testing.T) {
	for song, want := range map[string]string{
		"https://www.acfun.cn/v/ac4621380":                        "https://www.acfun.cn/v/ac4621380 1",
		"http://acfun.cn/v/ac35558093_10/?from=share#time":        "https://www.acfun.cn/v/ac35558093_10 10",
		"https://www.acfun.cn/v/ac35558093_0":                     "",
		"https://www.acfun.cn/v/ac35558093_10/more":               "",
		"https://www.acfun.cn/bangumi/aa6000000":                  "",
		"https://www.acfun.cn.example/v/ac4621380":                "其他站点",
		"https://media.example/?from=https://acfun.cn/v/ac123456": "其他站点",
	} {
		video, err := ParseAcFun(song)
		got := "其他站点"
		if err != nil {
			got = ""
		} else if video != nil {
			got = fmt.Sprint(video.url, " ", video.part)
		}
		if got != want {
			t.Errorf("%s：得到 %q，%v", song, got, err)
		}
	}
}

// 带签名的地址要原样按主备顺序使用，页面返回其他分 P 时不能播放。
func TestAcFunPage(t *testing.T) {
	playback := toJSON(t, map[string]any{"adaptationSet": []any{map[string]any{"representation": []any{
		map[string]any{"qualityType": "1080p", "height": 1920, "url": "https://cdn.example/high.m3u8"},
		map[string]any{
			"qualityType": "540p", "qualityLabel": "540P 清晰", "url": "https://cdn.example/main.m3u8?pkey=a%2Bb+c&safety_id=4",
			"backupUrl": []string{"file:///invalid", "https://backup.example/low.m3u8?pkey=b%3D"},
		},
		map[string]any{"qualityType": "360p", "url": "https://cdn.example/low.m3u8"},
	}}}})
	info := toJSON(t, map[string]any{
		"title":            `转义引号 " 和括号 } {`,
		"videoList":        []any{map[string]any{"id": "28353673"}, map[string]any{"id": "28353704"}},
		"currentVideoInfo": map[string]any{"id": 28353704, "ksPlayJson": playback},
	})
	html := "<script>window.pageInfo = window.videoInfo = " + info + "; other({});</script>"
	parse := func(song string) ([]acfunStream, error) {
		video, err := ParseAcFun(song)
		if err != nil {
			t.Fatal(err)
		}
		return video.parsePage(html)
	}
	streams, err := parse("https://www.acfun.cn/v/ac123_2")
	if err != nil {
		t.Fatal(err)
	}
	stream := chooseStream(streams, model.P480)
	want := "https://cdn.example/main.m3u8?pkey=a%2Bb+c&safety_id=4 https://backup.example/low.m3u8?pkey=b%3D"
	if got := strings.Trim(fmt.Sprint(stream.urls), "[]"); got != want || stream.label != "540P 清晰" || stream.quality != model.P480 {
		t.Errorf("得到 %v %s %s", stream.quality, stream.label, got)
	}
	if got := chooseStream(streams, model.P720P60).quality; got != model.P1080 {
		t.Errorf("720P60 选到了 %v", got)
	}
	if _, err := parse("https://www.acfun.cn/v/ac123_1"); err == nil {
		t.Error("页面返回的是另一个分 P，应当报错")
	}

	// 主地址失效时换用备用地址，时长按清单计算。
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Host {
		case "www.acfun.cn":
			io.WriteString(w, html)
		case "backup.example":
			io.WriteString(w, vodPlaylist)
		default:
			http.Error(w, "", http.StatusForbidden)
		}
	})
	media, err := ResolveDirect(t.Context(), "https://www.acfun.cn/v/ac123_2", model.Choice{Quality: model.P480, Format: model.HLS}, model.DirectMode(true))
	if err != nil {
		t.Fatal(err)
	}
	if media.URL != "https://backup.example/low.m3u8?pkey=b%3D" || media.Choice.Quality != model.P480 || media.Duration != 14 {
		t.Errorf("得到 %+v", media)
	}
}

func indexedFormat(itag int, mime string, height int) youtubeFormat {
	return youtubeFormat{
		Itag: itag, URL: "https://cdn.example/" + fmt.Sprint(itag), MIME: mime, Height: height, Bitrate: 1000, Size: 5000,
		InitRange: &youtubeRange{"0", "99"}, IndexRange: &youtubeRange{"100", "199"},
	}
}

func TestYouTubeFormats(t *testing.T) {
	video := indexedFormat(137, `video/mp4; codecs="avc1.640028"`, 1080)
	audio := indexedFormat(140, `audio/mp4; codecs="mp4a.40.2"`, 0)
	formats := []youtubeFormat{
		indexedFormat(136, `video/mp4; codecs="avc1.4d401f"`, 720), video,
		indexedFormat(400, `video/mp4; codecs="av01.0.08M.08"`, 1080), audio,
		indexedFormat(251, `audio/webm; codecs="opus"`, 0),
	}
	for limit, want := range map[int]int{720: 136, 1080: 137, 2160: 137} {
		v, a, err := chooseFormats(formats, limit)
		if err != nil || v.Itag != want || a.Itag != 140 {
			t.Errorf("上限 %d：%v %v %v", limit, v, a, err)
		}
	}
	if _, _, err := chooseFormats(formats, 360); err == nil {
		t.Error("没有不高于 360P 的视频轨，应当报错")
	}

	// 缺少音轨、索引或受 DRM 保护时必须报错，不能退回无法播放的地址。
	change := func(f youtubeFormat, edit func(*youtubeFormat)) youtubeFormat { edit(&f); return f }
	for name, formats := range map[string][]youtubeFormat{
		"没有音轨":    {video},
		"视频没有索引":  {change(video, func(f *youtubeFormat) { f.IndexRange = nil }), audio},
		"视频有 DRM": {change(video, func(f *youtubeFormat) { f.DRM = []string{"WIDEVINE"} }), audio},
		"音频没有头部":  {video, change(audio, func(f *youtubeFormat) { f.InitRange = nil })},
		"地址要解签名":  {change(video, func(f *youtubeFormat) { f.URL = "" }), audio},
	} {
		if _, _, err := chooseFormats(formats, 1080); err == nil {
			t.Errorf("%s：应当报错", name)
		}
	}
}

// 多语言视频要播原声。配音和压缩过动态范围的版本码率可能更高，不能只比码率。
func TestYouTubePrefersOriginalAudio(t *testing.T) {
	audio := func(bitrate int64, xtags string, isDefault, compressed bool) youtubeFormat {
		f := indexedFormat(140, `audio/mp4; codecs="mp4a.40.2"`, 0)
		f.URL += "?xtags=" + url.QueryEscape(xtags)
		f.Bitrate, f.AudioTrack.Default, f.Compressed = bitrate, isDefault, compressed
		return f
	}
	const dubbed, original = "acont=dubbed:lang=de", "acont=original:lang=en-US"
	for name, formats := range map[string][]youtubeFormat{
		"原声优先于默认的配音": {audio(3, original, false, false), audio(5, dubbed, true, false), audio(4, dubbed, false, false)},
		"没有原声标记时用默认": {audio(3, "lang=en", true, false), audio(5, dubbed, false, false)},
		"不压缩的版本优先":   {audio(3, "", false, false), audio(5, "drc=1", false, true)},
		"原声只有压缩版":    {audio(3, original+":drc=1", true, true), audio(5, dubbed, false, false)},
		"同等条件取高码率":   {audio(3, original, true, false), audio(2, original, true, false)},
	} {
		for range 2 {
			_, got, err := chooseFormats(append(formats, indexedFormat(137, `video/mp4; codecs="avc1.640028"`, 1080)), 1080)
			if err != nil || got.Bitrate != 3 {
				t.Errorf("%s：选中 %+v，%v", name, got, err)
			}
			slices.Reverse(formats)
		}
	}
}

func TestYouTubeLinks(t *testing.T) {
	const id = "dQw4w9WgXcQ"
	for song, want := range map[string]string{
		"https://youtu.be/" + id + "?t=30":                     id,
		"https://www.youtube.com/watch?v=" + id + "&list=x":    id,
		"https://m.youtube.com/shorts/" + id:                   id,
		"https://youtube.com/live/" + id + "/":                 id,
		"https://youtube.com/playlist?list=x":                  "",
		"https://youtube.com.evil.test/watch?v=dQw4w9WgXcQ":    "",
		"https://youtube.com/watch?v=dQw4w9WgXc":               "",
		"https://youtube.com/watch?v=dQw4w9WgX%2FQ":            "",
		"https://media.example/watch?u=https://youtu.be/" + id: "",
	} {
		if got := youtubeID(song); got != want {
			t.Errorf("%s：得到 %q", song, got)
		}
	}
	if !IsYouTube("https://youtube.com/playlist?list=x") || IsYouTube("https://youtube.com.evil.test/watch?v="+id) {
		t.Error("YouTube 域名识别有误")
	}
}

// youtube 内存中的 YouTube，依次分配 visitors 中的访客。
type youtube struct {
	visitors []string
	// restricted 只能读取媒体开头的访客。
	restricted map[string]bool
	// playability 视频的可播放状态。
	playability map[string]any
	// queried 查询视频时使用的访客。
	queried []string
}

func newYouTube(t *testing.T, visitors ...string) *youtube {
	t.Helper()
	y := &youtube{visitors: visitors, restricted: map[string]bool{}, playability: map[string]any{"status": "OK"}}
	lastVisitor.Store(nil)
	t.Cleanup(func() { lastVisitor.Store(nil) })
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/sw.js_data":
			if len(y.visitors) == 0 {
				http.Error(w, "", http.StatusTooManyRequests)
				return
			}
			device := make([]any, 14)
			device[0], device[1], device[13] = "en", "JP", y.visitors[0]
			y.visitors = y.visitors[1:]
			io.WriteString(w, ")]}'"+toJSON(t, []any{[]any{nil, nil, []any{[]any{device}}}}))
		case r.Host == "cdn.example":
			if r.Header.Get("Range") != "bytes=4999-4999" {
				t.Errorf("试读了 %s 的 %s", r.URL, r.Header.Get("Range"))
			}
			if y.restricted[r.URL.Query().Get("visitor")] {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Range", "bytes 4999-4999/5000")
			w.WriteHeader(http.StatusPartialContent)
			io.WriteString(w, "x")
		default:
			var body struct {
				Context struct {
					Client struct{ VisitorData string }
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			visitor := body.Context.Client.VisitorData
			y.queried = append(y.queried, visitor)
			formats := []youtubeFormat{
				indexedFormat(137, `video/mp4; codecs="avc1.640028"`, 1080), indexedFormat(140, `audio/mp4; codecs="mp4a.40.2"`, 0),
			}
			for i := range formats {
				formats[i].URL += "?visitor=" + visitor
			}
			io.WriteString(w, toJSON(t, map[string]any{
				"playabilityStatus": y.playability,
				"videoDetails":      map[string]any{"lengthSeconds": "241"},
				"streamingData":     map[string]any{"adaptiveFormats": formats},
			}))
		}
	})
	return y
}

const youtubeSong = "https://youtu.be/dQw4w9WgXcQ"

func TestResolveYouTube(t *testing.T) {
	y := newYouTube(t, "a")
	media, err := ResolveYouTube(t.Context(), youtubeSong, 1080)
	if err != nil {
		t.Fatal(err)
	}
	if media.Quality != model.P1080 || media.Duration != 241 || media.Tracks == nil || media.VideoURL != "https://cdn.example/137?visitor=a" {
		t.Errorf("得到 %+v", media)
	}
	// 视频不能播放时把原因告诉用户。
	y.playability = map[string]any{"status": "LOGIN_REQUIRED", "reason": "请登录"}
	if _, err := ResolveYouTube(t.Context(), youtubeSong, 1080); err == nil || !strings.Contains(err.Error(), "请登录") {
		t.Errorf("得到 %v", err)
	}
}

// 部分访客只能读取媒体开头，不能把这样的地址交给播放器。
func TestYouTubeReplacesRestrictedVisitors(t *testing.T) {
	y := newYouTube(t, "a", "b", "c", "d", "e", "f")
	resolve := func(want string) {
		t.Helper()
		y.queried = nil
		media, err := ResolveYouTube(t.Context(), youtubeSong, 1080)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(y.queried, ""); got != want || !strings.HasSuffix(media.AudioURL, "="+want[len(want)-1:]) {
			t.Errorf("依次用了访客 %s，应为 %s；音轨地址 %s", got, want, media.AudioURL)
		}
	}
	y.restricted["a"] = true
	resolve("ab")
	resolve("b") // 可用的访客继续使用
	y.restricted["b"] = true
	resolve("bc")

	for _, visitor := range []string{"c", "d", "e"} {
		y.restricted[visitor] = true
	}
	y.queried = nil
	if media, err := ResolveYouTube(t.Context(), youtubeSong, 1080); err != errRestricted || strings.Join(y.queried, "") != "cde" {
		t.Errorf("依次用了访客 %v，得到 %+v，%v", y.queried, media, err)
	}
	resolve("f") // 受限的访客不留给下一次
}

// 设备直连时，写明格式的地址连同签名参数原样交给设备，也不发起请求。
func TestResolveDirect(t *testing.T) {
	serve(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("不应请求 %s", r.URL) })
	preferred := model.Choice{Quality: model.P720, Format: model.MP4}
	const signed = "https://media.example/song.mp4?sig=a%2Fb+c&expires=1"
	media, err := ResolveDirect(t.Context(), signed, preferred, model.DirectMode(false))
	if err != nil || media.URL != signed || media.Choice.Format != model.MP4 {
		t.Errorf("得到 %+v，%v", media, err)
	}
	for _, song := range []string{"https://youtu.be/dQw4w9WgXcQ", "https://acfun.cn/v/ac123"} {
		_, err := ResolveDirect(t.Context(), song, preferred, model.DirectMode(false))
		if _, ok := errors.AsType[*model.UnavailableError](err); !ok {
			t.Errorf("%s 应提示调整设置：%v", song, err)
		}
	}
	for _, song := range []string{"不是地址", "https://media.example/song.ts"} {
		if media, err := ResolveDirect(t.Context(), song, preferred, model.DirectMode(true)); err == nil {
			t.Errorf("%s 不应可用：%+v", song, media)
		}
	}
}

// 公开视频要能读到文件中段和末尾。
func TestNetworkYouTube(t *testing.T) {
	if os.Getenv("KARAMAS_NETWORK_TEST") == "" {
		t.Skip("需要访问 YouTube，设置 KARAMAS_NETWORK_TEST=1 时运行")
	}
	for height, quality := range map[int]model.Quality{720: model.P720, 1080: model.P1080} {
		media, err := ResolveYouTube(t.Context(), "https://www.youtube.com/watch?v=_1gTMhvRtB8", height)
		if err != nil {
			t.Fatal(err)
		}
		if media.Quality != quality || media.Duration == 0 || media.Tracks == nil {
			t.Errorf("%dP：%+v", height, media)
		}
		for _, address := range []string{media.VideoURL, media.AudioURL} {
			size := rangeSize(t, address, 0)
			rangeSize(t, address, size/2)
			rangeSize(t, address, size-65536)
		}
	}
}

// rangeSize 读取 start 起的 64 KiB，返回文件大小。
func rangeSize(t *testing.T, address string, start int64) (size int64) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", upstream.VisionOSUserAgent)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+65535))
	resp, err := upstream.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusPartialContent || len(data) != 65536 {
		t.Fatalf("从 %d 读取：HTTP %d，%d 字节，%v", start, resp.StatusCode, len(data), err)
	}
	fmt.Sscanf(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-%d/%%d", start, start+65535), &size)
	return size
}
