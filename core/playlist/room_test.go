package playlist

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

// room 内存中的点歌台。测试自行决定何时完成握手、何时以及怎样回应请求，须在 synctest 内使用。
type room struct {
	*Manager
	t          *testing.T
	calls      chan *call
	handshakes chan *call
	played     chan string
}

// call 客户端发来的一次请求。
type call struct {
	path      string
	query     map[string][]string
	requestID string
	body      map[string]any
	reply     chan response
	// gone 在客户端放弃请求后关闭。
	gone   chan struct{}
	socket chan *websocket.Conn
}

type response struct {
	code int
	body string
}

func newRoom(t *testing.T) *room {
	t.Helper()
	r := &room{t: t, calls: make(chan *call, 100), handshakes: make(chan *call, 100), played: make(chan string, 100)}
	server := httptest.NewTestServer(t, http.HandlerFunc(r.serve))
	transport := client.Transport
	client.Transport = server.Client().Transport
	t.Cleanup(func() {
		// 此时会话已取消，等后台协程都退出再换回。
		synctest.Wait()
		client.Transport = transport
	})
	r.Manager = NewManager("http://room.example/", "test", func(url string) { r.played <- url })
	return r
}

func (r *room) serve(w http.ResponseWriter, req *http.Request) {
	c := &call{
		path: strings.TrimPrefix(req.URL.Path, "/api/"), query: req.URL.Query(), requestID: req.Header.Get("request-id"),
		reply: make(chan response, 1), gone: make(chan struct{}), socket: make(chan *websocket.Conn, 1),
	}
	if req.URL.Query().Get("roomId") != "test" || !strings.HasPrefix(req.UserAgent(), "karamas/") {
		r.t.Errorf("请求 %s 的标识为 %q", req.URL, req.UserAgent())
	}
	if req.Method == http.MethodPost {
		if err := json.NewDecoder(req.Body).Decode(&c.body); err != nil {
			r.t.Error(err)
		}
	}
	calls := r.calls
	if c.path == "ws" {
		calls = r.handshakes
	}
	calls <- c
	select {
	case <-req.Context().Done():
		close(c.gone)
	case reply := <-c.reply:
		switch {
		case c.path == "ws":
			conn, err := websocket.Accept(w, req, nil)
			if err != nil {
				r.t.Error(err)
				return
			}
			c.socket <- conn
		case reply.code == 0:
			// 点歌台可能已经处理了请求，只是响应没有送达。
			panic(http.ErrAbortHandler)
		default:
			w.WriteHeader(reply.code)
			w.Write([]byte(reply.body))
		}
	}
}

func take[T any](t *testing.T, name string, values <-chan T) T {
	t.Helper()
	synctest.Wait()
	select {
	case value := <-values:
		return value
	default:
		t.Fatalf("没有等到%s", name)
		panic("unreachable")
	}
}

// expect 取出已经到达的下一个请求。
func (r *room) expect(path string) *call {
	r.t.Helper()
	c := take(r.t, "请求 "+path, r.calls)
	if c.path != path {
		r.t.Fatalf("请求了 %s，应为 %s", c.path, path)
	}
	return c
}

func (r *room) expectIdle() {
	r.t.Helper()
	synctest.Wait()
	select {
	case c := <-r.calls:
		r.t.Fatalf("多请求了一次 %s", c.path)
	case url := <-r.played:
		r.t.Fatalf("多投屏了一次 %s", url)
	default:
	}
}

func (r *room) expectPlayed(url string) {
	r.t.Helper()
	if got := take(r.t, "投屏 "+url, r.played); got != url {
		r.t.Fatalf("投屏了 %s，应为 %s", got, url)
	}
}

// sync 回应一次歌单请求，当前歌曲是 id。
func (r *room) sync(id string) {
	r.t.Helper()
	r.expect("songListInfo").reply <- list(id, id)
	r.expectPlayed(id)
}

func (r *room) expectSong(hash, id string) {
	r.t.Helper()
	synctest.Wait()
	r.Gate.Lock()
	defer r.Gate.Unlock()
	got := ""
	if song := r.Gate.Song(); song != nil {
		got = song.ID
	}
	if r.currentHash() != hash || got != id {
		r.t.Fatalf("歌单 %s 的当前歌曲是 %q，应为 %s 的 %q", r.currentHash(), got, hash, id)
	}
}

// accept 完成握手。
func (r *room) accept() *websocket.Conn {
	r.t.Helper()
	c := take(r.t, "WebSocket 握手", r.handshakes)
	c.reply <- response{}
	conn := take(r.t, "WebSocket 连接", c.socket)
	r.t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func (r *room) send(conn *websocket.Conn, value any) {
	r.t.Helper()
	if err := conn.Write(r.t.Context(), websocket.MessageText, encode(r.t, value)); err != nil {
		r.t.Fatal(err)
	}
}

// online 启动同步并连上 WebSocket，完成进房和连接后的两次 HTTP 同步。
func (r *room) online(remote *Remote) *websocket.Conn {
	r.t.Helper()
	go r.Run(r.t.Context(), remote)
	r.sync("entry")
	conn := r.accept()
	r.sync("online")
	return conn
}

type object = map[string]any

func encode(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// list 生成歌单响应，每首歌的 id 和地址相同。
func list(hash, singing string, queued ...string) response {
	entries := []object{}
	for _, id := range queued {
		entries = append(entries, object{"id": id, "url": id, "title": id})
	}
	body, _ := json.Marshal(object{"changed": true, "hash": hash, "list": object{
		"singing": object{"id": singing, "url": singing, "title": singing}, "queued": entries, "sung": []any{},
	}})
	return response{200, string(body)}
}

var (
	unchanged   = response{200, `{"changed":false}`}
	unavailable = response{503, ""}
	rejected    = response{200, `{"success":false,"code":"REJECT"}`}
	accepted    = response{200, `{"success":true}`}
)

func songObject(id string) any {
	if id == "" {
		return nil
	}
	return object{"id": id, "url": id}
}

// notice 生成带摘要的歌单通知，id 为空表示没有这首歌。
func notice(hash, singing, next string) object {
	queued := 0
	if next != "" {
		queued = 2
	}
	return object{"type": "UPDATE", "hash": hash, "summary": object{
		"singing": songObject(singing), "next": songObject(next), "queuedCount": queued, "sungCount": 4,
	}}
}

// background 在后台执行，返回结果通道。
func background(run func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- run() }()
	return done
}

func bubble(t *testing.T, name string, test func(t *testing.T, r *room)) {
	t.Run(name, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { test(t, newRoom(t)) })
	})
}

func (r *room) refresh() <-chan error {
	return background(func() error { return r.Refresh(r.t.Context()) })
}

func (r *room) advance(ctx context.Context) *Song {
	r.Gate.Lock()
	defer r.Gate.Unlock()
	return r.AdvanceLocked(ctx)
}

func (r *room) confirmPlay() {
	r.t.Helper()
	r.Gate.Lock()
	defer r.Gate.Unlock()
	confirm(r.t, r.Gate, false)
}

func wait(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}
