package playlist

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func cancelled(t *testing.T) context.Context {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return ctx
}

func (r *room) setHash(hash string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hash = hash
}

func TestAdvanceRetries(t *testing.T) {
	// 重试必须沿用原来的歌单和请求标识，否则响应丢失时会多切一首。
	bubble(t, "沿用原请求直到有结果", func(t *testing.T, r *room) {
		r.setHash("H0")
		if next := r.advance(t.Context()); next != nil {
			t.Fatalf("不知道下一首时换到了 %+v", next)
		}
		first := r.expect("nextSong")
		first.reply <- unavailable
		r.setHash("H1")
		for _, reply := range []response{{}, {200, `{"pending":true}`}, rejected} {
			wait(retryInterval)
			retry := r.expect("nextSong")
			if retry.body["idArrayHash"] != "H0" || retry.requestID != first.requestID || first.requestID == "" {
				t.Errorf("重试用了 %v、%q", retry.body, retry.requestID)
			}
			retry.reply <- reply
		}
		wait(retryInterval)
		r.expectIdle()

		done := background(func() error { return r.SwitchSong(t.Context(), true) })
		manual := r.expect("nextSong")
		if manual.body["idArrayHash"] != "H1" || manual.requestID == first.requestID {
			t.Errorf("手动切歌用了 %v、%q", manual.body, manual.requestID)
		}
		manual.reply <- accepted
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	// 设备已重新起播，旧的切歌请求再生效会多切一首。
	bubble(t, "起播成功后放弃", func(t *testing.T, r *room) {
		r.Gate.SwitchTo(songA)
		r.advance(t.Context())
		r.expect("nextSong").reply <- unavailable
		wait(0)
		r.confirmPlay()
		wait(retryInterval)
		r.expectIdle()
	})

	bubble(t, "会话结束后放弃", func(t *testing.T, r *room) {
		ctx, cancel := context.WithCancel(t.Context())
		r.advance(ctx)
		r.expect("nextSong").reply <- unavailable
		wait(0)
		cancel()
		wait(retryInterval)
		r.expectIdle()
	})
}

func TestSyncProtectsProgress(t *testing.T) {
	bubble(t, "只在换歌时屏蔽进度", func(t *testing.T, r *room) {
		sync := func(reply response) {
			go r.syncHTTP(t.Context(), true)
			r.expect("songListInfo").reply <- reply
			wait(0)
		}
		expect := func(current, want int) {
			t.Helper()
			r.Gate.Lock()
			defer r.Gate.Unlock()
			if got, _ := r.Gate.Filter(r.Gate.Revision(), current, 300); got != want {
				t.Errorf("进度 %d 得到 %d，应为 %d", current, got, want)
			}
		}
		sync(list("H0", "A"))
		r.expectPlayed("A")
		r.confirmPlay()
		expect(240, 240)
		// 当前歌曲不变时，不重放也不打断进度，只更新显示的信息。
		sync(response{200, `{"changed":true,"hash":"H1","list":{"singing":{"id":"A","url":"A","addedBy":"小明"}}}`})
		r.expectIdle()
		expect(241, 241)
		if song := r.Gate.Song(); song.AddedBy != "小明" {
			t.Errorf("点歌人没有更新：%+v", song)
		}
		sync(list("H2", "B"))
		r.expectPlayed("B")
		expect(241, -1)
		r.confirmPlay()
		expect(1, 1)
		sync(unchanged)
		r.expectIdle()
		r.expectSong("H2", "B")
	})

	bubble(t, "同一地址点两次要播两次", func(t *testing.T, r *room) {
		for _, id := range []string{"A", "B"} {
			go r.syncHTTP(t.Context(), true)
			r.expect("songListInfo").reply <- response{200, `{"changed":true,"hash":"` + id + `","list":{"singing":{"id":"` + id + `","url":"BV-same"}}}`}
			r.expectPlayed("BV-same")
		}
	})
}

// playA 让房间和设备都在播 A，待唱队首是 B。
func (r *room) playA() {
	r.t.Helper()
	go r.syncHTTP(r.t.Context(), true)
	r.expect("songListInfo").reply <- list("H0", "A", "B")
	r.expectPlayed("A")
	r.confirmPlay()
}

func (r *room) wakeSync() {
	r.t.Helper()
	take(r.t, "核对歌单的通知", r.wake)
	go r.syncHTTP(r.t.Context(), true)
}

func TestAdvanceBeforeRoomConfirms(t *testing.T) {
	bubble(t, "房间确认后不重新换歌", func(t *testing.T, r *room) {
		r.playA()
		if next := r.advance(t.Context()); next == nil || next.ID != "B" {
			t.Fatalf("换到了 %+v", next)
		}
		r.confirmPlay()
		request := r.expect("nextSong")
		if request.body["idArrayHash"] != "H0" {
			t.Errorf("用 %v 请求切歌", request.body)
		}
		request.reply <- accepted
		wait(0)
		r.Gate.Lock()
		revision := r.Gate.Revision()
		r.Gate.Unlock()
		go r.syncHTTP(t.Context(), true)
		r.expect("songListInfo").reply <- list("H1", "B")
		// 仍会通知，由引擎按「已确认在播」跳过。
		r.expectPlayed("B")
		r.Gate.Lock()
		defer r.Gate.Unlock()
		if !r.Gate.Confirmed("B") || r.Gate.Revision() != revision {
			t.Error("房间确认打断了设备的播放")
		}
	})

	// 切歌未确认、房间仍是原来的歌时，不能立刻重放原来的歌：
	// 先用最新歌单再请求一次下一首，仍未切走才让设备回到房间当前的歌。
	bubble(t, "未确认时先再请求一次", func(t *testing.T, r *room) {
		r.playA()
		r.advance(t.Context())
		r.expect("nextSong").reply <- rejected
		r.wakeSync()
		r.expect("songListInfo").reply <- list("H1", "A", "C")
		again := r.expect("nextSong")
		if again.body["idArrayHash"] != "H1" {
			t.Errorf("第二次用了 %v", again.body)
		}
		r.expectSong("H1", "B")
		r.expectIdle()
		again.reply <- rejected
		r.wakeSync()
		r.expect("songListInfo").reply <- unchanged
		r.expectPlayed("A")
		r.expectSong("H1", "A")
		r.expectIdle()
	})

	// 别人在网页上切了歌，设备要跟着房间走，旧请求不再继续。
	bubble(t, "房间换成别的歌时放弃", func(t *testing.T, r *room) {
		r.playA()
		r.advance(t.Context())
		r.expect("nextSong").reply <- unavailable
		wait(0)
		go r.syncHTTP(t.Context(), true)
		r.expect("songListInfo").reply <- list("H1", "C")
		r.expectPlayed("C")
		r.expectSong("H1", "C")
		wait(retryInterval)
		r.expectIdle()
	})
}

func TestEditCurrentPart(t *testing.T) {
	const first, second = "bilibili://video/BV1LS4MzKE8y?page=0", "bilibili://video/BV1LS4MzKE8y?page=1"
	entry := func(hash, url string) response {
		return response{200, `{"changed":true,"hash":"` + hash + `","list":{"singing":{"id":"A","url":"` + url + `","title":"歌名"}}}`}
	}
	bubble(t, "改分 P 后由同步重放一次", func(t *testing.T, r *room) {
		go r.syncHTTP(t.Context(), true)
		r.expect("songListInfo").reply <- entry("H0", first)
		r.expectPlayed("BV1LS4MzKE8y-page0")

		var song *CurrentSong
		done := background(func() (err error) { song, err = r.CurrentSong(t.Context()); return })
		r.expect("songListInfo").reply <- entry("H0", first)
		if err := <-done; err != nil || *song != (CurrentSong{"A", first, "歌名", "H0"}) {
			t.Fatalf("当前歌曲为 %+v，%v", song, err)
		}
		done = background(func() error { return r.EditCurrentPart(t.Context(), song, second) })
		edit := r.expect("editSong")
		if want := (object{"songId": "A", "patch": object{"url": second}}); !reflect.DeepEqual(edit.body, want) {
			t.Errorf("提交了 %v", edit.body)
		}
		edit.reply <- response{200, `{"success":true,"hash":"H1"}`}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		r.expectSong("H0", "A")

		for range 2 {
			go r.syncHTTP(t.Context(), true)
			r.expect("songListInfo").reply <- entry("H1", second)
		}
		r.expectPlayed("BV1LS4MzKE8y-page1")
		r.expectIdle()
	})

	song := &CurrentSong{ID: "A", URL: first, Title: "歌名", RoomHash: "H0"}
	bubble(t, "旧版点歌台改用旧接口", func(t *testing.T, r *room) {
		done := background(func() error { return r.EditCurrentPart(t.Context(), song, second) })
		r.expect("editSong").reply <- response{404, ""}
		edit := r.expect("editCurrentSong")
		if want := (object{"idArrayHash": "H0", "song": object{"id": "A", "title": "歌名", "url": second}}); !reflect.DeepEqual(edit.body, want) {
			t.Errorf("提交了 %v", edit.body)
		}
		edit.reply <- accepted
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	// 错误码决定页面提示重试还是刷新确认：结果不明时不能让用户以为没有生效。
	bubble(t, "失败时的错误码", func(t *testing.T, r *room) {
		for _, c := range []struct {
			reply response
			code  string
		}{
			{response{}, "RESULT_UNKNOWN"},
			{unavailable, "RESULT_UNKNOWN"},
			{response{200, "{}"}, "RESULT_UNKNOWN"},
			{response{400, ""}, "ROOM_ERROR"},
			{response{200, `{"success":false}`}, "ROOM_ERROR"},
			{rejected, "STALE_CONTEXT"},
		} {
			done := background(func() error { return r.EditCurrentPart(t.Context(), song, second) })
			r.expect("editSong").reply <- c.reply
			if failure, ok := errors.AsType[*Error](<-done); !ok || failure.Code != c.code {
				t.Errorf("%+v 得到 %+v，应为 %s", c.reply, failure, c.code)
			}
		}
		done := background(func() error { _, err := r.CurrentSong(t.Context()); return err })
		r.expect("songListInfo").reply <- response{200, `{"changed":true,"hash":"H","list":{"singing":null}}`}
		if failure, ok := errors.AsType[*Error](<-done); !ok || failure.Code != "NO_CURRENT_SONG" {
			t.Errorf("没有歌曲时得到 %+v", failure)
		}
	})
}

func TestRemote(t *testing.T) {
	const register = `{"type":"remote:register"}`
	const unregister = `{"v":1,"type":"remote:unregister"}`
	expect := func(t *testing.T, remote *Remote, want RemoteStatus) {
		t.Helper()
		wait(0)
		if status, _ := remote.Status(); status != want {
			t.Fatalf("遥控状态为 %+v，应为 %+v", status, want)
		}
	}
	registered := RemoteStatus{Phase: RemoteRegistered, SessionID: "S1"}

	bubble(t, "注册、上报、停用和重连", func(t *testing.T, r *room) {
		remote := NewRemote([]byte(register), true)
		conn := r.online(remote)
		if frame := readFrame(t, conn); frame != register {
			t.Fatalf("注册帧为 %s", frame)
		}
		expect(t, remote, RemoteStatus{Phase: RemotePending})
		r.send(conn, object{"type": "remote:registered", "sessionId": "S1"})
		expect(t, remote, registered)

		// 会话不符的命令和状态帧都不处理。
		for _, session := range []string{"旧会话", "S1"} {
			r.send(conn, object{"type": "remote:command", "sessionId": session, "command": "seek", "payload": object{"seconds": 3}})
			remote.Publish(session, []byte(session))
			wait(0)
		}
		if command := take(t, "遥控命令", remote.Commands()); command.SessionID != "S1" || command.Payload["seconds"] != 3.0 {
			t.Errorf("命令为 %+v", command)
		}
		if frame := readFrame(t, conn); frame != "S1" {
			t.Errorf("上报了 %s", frame)
		}

		done := background(func() error { return remote.SetEnabled(t.Context(), false) })
		if frame := readFrame(t, conn); frame != unregister {
			t.Fatalf("注销帧为 %s", frame)
		}
		if remote.Accepts("S1") {
			t.Error("停用后仍接受命令")
		}
		r.send(conn, object{"type": "remote:unregistered"})
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		expect(t, remote, RemoteStatus{Phase: RemoteDisabled})

		// 断线期间只保存开关，重连后重新注册。
		conn.CloseNow()
		expect(t, remote, RemoteStatus{Phase: RemoteDisconnected})
		if err := remote.SetEnabled(t.Context(), true); err != nil {
			t.Fatal(err)
		}
		wait(wsReconnectDelay)
		if frame := readFrame(t, r.accept()); frame != register {
			t.Errorf("重连后发送了 %s", frame)
		}
	})

	bubble(t, "启用失败时恢复为停用", func(t *testing.T, r *room) {
		remote := NewRemote([]byte(register), false)
		conn := r.online(remote)
		for _, answer := range []object{{"type": "remote:error", "msg": "名额已满"}, nil} {
			expect(t, remote, RemoteStatus{Phase: RemoteDisabled})
			started := time.Now()
			done := background(func() error { return remote.SetEnabled(t.Context(), true) })
			if frame := readFrame(t, conn); frame != register {
				t.Fatalf("注册帧为 %s", frame)
			}
			if answer != nil {
				r.send(conn, answer)
			}
			err := <-done
			if err == nil || answer != nil && err.Error() != "名额已满" {
				t.Fatalf("启用结果为 %v", err)
			}
			if answer == nil && time.Since(started) != remoteConfirmTimeout {
				t.Errorf("等待了 %v", time.Since(started))
			}
			if frame := readFrame(t, conn); frame != unregister {
				t.Fatalf("注销帧为 %s", frame)
			}
			r.send(conn, object{"type": "remote:unregistered"})
		}
	})
}
