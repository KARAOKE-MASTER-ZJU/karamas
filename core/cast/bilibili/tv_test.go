package bilibili

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"

	"karamas/core/bilibili"
	"karamas/core/cast"
	"karamas/core/model"
)

// tv 内存中的 B 站接口和小电视广播服务。测试自行决定何时响应命令、何时推送回传，须在 synctest 内使用。
type tv struct {
	*caster
	t        *testing.T
	commands chan *pendingCommand
	streams  chan *stream
	// refuseStream 设置后不接受广播连接。
	refuseStream bool
}

// pendingCommand 等待响应的一条投屏命令。
type pendingCommand struct {
	form  url.Values
	extra map[string]any
	reply chan string
}

// stream 一条广播双向流。
type stream struct {
	t      *testing.T
	header http.Header
	// remote 客户端地址，每条连接不同。
	remote string
	// sent 客户端发来的消息，流断开后关闭。
	sent chan frame
	push chan message
	end  chan struct{}
	// last 已经收到的最大编号。
	last int64
}

const played = `{"code":0,"message":"0"}`

func newTV(t *testing.T) *tv {
	t.Helper()
	v := &tv{t: t, commands: make(chan *pendingCommand, 10), streams: make(chan *stream, 10)}
	api := httptest.NewTestServer(t, http.HandlerFunc(v.serveAPI))
	broadcast := httptest.NewTestServer(t, http.HandlerFunc(v.serveTunnel))
	broadcast.EnableHTTP2 = true
	memory := broadcast.Client().Transport.(*http.Transport)
	direct := tunnel.Transport.(*http.Transport).Clone()
	direct.TLSClientConfig, direct.DialTLSContext = memory.TLSClientConfig, memory.DialTLSContext

	apiTransport, tunnelTransport := bilibili.Client.Transport, tunnel.Transport
	bilibili.Client.Transport, tunnel.Transport = api.Client().Transport, direct
	t.Cleanup(func() {
		if v.caster != nil {
			v.Close()
		}
		synctest.Wait()
		bilibili.Client.Transport, tunnel.Transport = apiTransport, tunnelTransport
	})
	return v
}

// serve 用 handler 代替 B 站接口。
func serve(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	transport := bilibili.Client.Transport
	bilibili.Client.Transport = httptest.NewTestServer(t, handler).Client().Transport
	t.Cleanup(func() { bilibili.Client.Transport = transport })
}

func (v *tv) connect() {
	v.caster = NewCaster(&bilibili.Session{AccessToken: "test-token", MID: 42}, "tv", "sender", model.P1080).(*caster)
}

func (v *tv) serveAPI(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/x/player/pagelist":
		io.WriteString(w, `{"code":0,"data":[{"page":1,"cid":137649199,"duration":180},{"page":2,"cid":137649200,"duration":100}]}`)
	case "/x/tv/stream/cmd":
		r.ParseForm()
		c := &pendingCommand{form: r.PostForm, reply: make(chan string)}
		if err := json.Unmarshal([]byte(c.form.Get("extra")), &c.extra); err != nil {
			v.t.Error(err)
		}
		v.commands <- c
		select {
		case body := <-c.reply:
			io.WriteString(w, body)
		case <-r.Context().Done():
		}
	default:
		http.NotFound(w, r)
	}
}

func (v *tv) serveTunnel(w http.ResponseWriter, r *http.Request) {
	if v.refuseStream {
		panic(http.ErrAbortHandler)
	}
	s := &stream{
		t: v.t, header: r.Header, remote: r.RemoteAddr, sent: make(chan frame, 100), push: make(chan message, 100), end: make(chan struct{}), last: -1,
	}
	go func() {
		defer close(s.sent)
		for {
			f, err := readFrame(r.Body)
			if err != nil {
				return
			}
			s.sent <- f
		}
	}()
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	v.streams <- s
	for {
		select {
		case m := <-s.push:
			w.Write(encodeFrame(m))
			w.(http.Flusher).Flush()
		case <-s.end:
			return
		case <-r.Context().Done():
			return
		}
	}
}

func take[T any](t *testing.T, name string, values <-chan T) T {
	t.Helper()
	synctest.Wait()
	select {
	case value, ok := <-values:
		if ok {
			return value
		}
	default:
	}
	t.Fatalf("没有等到%s", name)
	panic("unreachable")
}

func empty[T any](t *testing.T, name string, values <-chan T) {
	t.Helper()
	synctest.Wait()
	select {
	case value, ok := <-values:
		if ok {
			t.Fatalf("多出的%s：%+v", name, value)
		}
	default:
	}
}

// play 开始投屏，返回等待响应的播放命令和播放结果。
func (v *tv) play(song string) (*pendingCommand, <-chan error) {
	v.t.Helper()
	result := make(chan error, 1)
	go func() { result <- v.PlaySong(v.t.Context(), song) }()
	c := take(v.t, "播放命令", v.commands)
	if c.form.Get("command") != "1" {
		v.t.Fatalf("播放歌曲发出了命令 %v", c.form)
	}
	return c, result
}

// playing 投屏成功并返回投屏编号。
func (v *tv) playing(song string) string {
	v.t.Helper()
	c, result := v.play(song)
	c.reply <- played
	if err := take(v.t, "播放结果", result); err != nil {
		v.t.Fatal(err)
	}
	return c.id()
}

func (c *pendingCommand) id() string {
	id, _ := c.extra["bizSessionId"].(string)
	return id
}

func (v *tv) wantSnapshot(current, total int, playing bool) {
	v.t.Helper()
	synctest.Wait()
	s, ok := v.Snapshot()
	if want := (cast.Snapshot{Progress: cast.Progress{Current: current, Total: total}, Playing: playing}); !ok || s != want {
		v.t.Errorf("快照 = %+v（%v），应为 %+v", s, ok, want)
	}
}

// next 取出客户端发来的下一条消息，编号必须递增。
func (s *stream) next(method string) frame {
	s.t.Helper()
	f := take(s.t, method, s.sent)
	if f.target != service+method || f.sequence <= s.last || f.id != f.sequence {
		s.t.Fatalf("收到 %+v，应为 %s，编号大于 %d", f, method, s.last)
	}
	s.last = f.sequence
	return f
}

func (s *stream) reply(method string, sequence, status int64) {
	options := message(nil).number(2, sequence).nested(4, message(nil).number(1, status))
	s.push <- message(nil).nested(1, options).text(2, service+method)
}

// subscribe 应答鉴权和两项订阅。
func (s *stream) subscribe() {
	s.t.Helper()
	s.reply("Auth", s.next("Auth").sequence, 0)
	for range 2 {
		s.reply("Subscribe", s.next("Subscribe").sequence, 0)
	}
}

// state 电视回传的一条状态。
type state struct {
	command  command
	position int64
	duration int64
	aid, cid int64
	playback string
}

func (r state) encode() message {
	extra := fmt.Sprintf(`{"bizSessionId":%q,"duration":%d}`, r.playback, r.duration)
	if r.duration == 0 {
		extra = fmt.Sprintf(`{"bizSessionId":%q,"duration":null}`, r.playback)
	}
	return message(nil).number(1, int64(r.command)).number(2, 42).number(3, r.aid).number(4, r.cid).
		number(8, r.position).text(9, extra)
}

func (s *stream) report(states ...state) {
	for _, r := range states {
		body := message(nil).text(1, "type.googleapis.com/bilibili.broadcast.message.tv.ProjReply").nested(2, r.encode())
		s.push <- message(nil).text(2, topicProj).nested(3, body)
	}
}

// fields 读取消息的全部字段，整数和字符串都按文本返回。
func fields(t *testing.T, data []byte) map[int]string {
	t.Helper()
	values := map[int]string{}
	if err := decode(data, func(field int, number int64, value []byte) error {
		if len(value) > 0 {
			values[field] = strings.Join([]string{values[field], string(value)}, "")
		} else {
			values[field] = fmt.Sprint(number)
		}
		return nil
	}); err != nil {
		t.Error(err)
	}
	return values
}
