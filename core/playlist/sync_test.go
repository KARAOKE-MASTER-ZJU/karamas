package playlist

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestConnection(t *testing.T) {
	bubble(t, "握手卡住时不耽误歌单同步", func(t *testing.T, r *room) {
		go r.Run(t.Context(), nil)
		stalled := take(t, "WebSocket 握手", r.handshakes)
		r.sync("first")
		wait(offlineSyncInterval)
		r.sync("second")
		wait(wsConnectTimeout - offlineSyncInterval)
		r.sync("third")
		<-stalled.gone
		wait(wsReconnectDelay)
		take(t, "重新握手", r.handshakes)
	})

	bubble(t, "断线后立即同步并改为离线间隔", func(t *testing.T, r *room) {
		conn := r.online(nil)
		conn.CloseNow()
		r.sync("disconnected")
		wait(offlineSyncInterval - wsReconnectDelay)
		wait(wsReconnectDelay)
		r.sync("offline")
	})

	// 对方不再响应时，HTTP 同步卡住也不影响重连。
	bubble(t, "心跳没有回应时重连", func(t *testing.T, r *room) {
		conn := r.online(nil)
		wait(wsPingInterval + wsReplyTimeout)
		if _, _, err := conn.Read(t.Context()); err == nil {
			t.Fatal("超时后连接仍未断开")
		}
		r.expect("songListInfo")
		wait(wsReconnectDelay)
		r.accept()
	})

	// 有的服务端或中间代理不回应 Ping，但消息仍能送达。
	bubble(t, "收到消息也算心跳回应", func(t *testing.T, r *room) {
		conn := r.online(nil)
		wait(wsPingInterval)
		r.send(conn, object{"type": "UPDATE", "hash": "new"})
		r.sync("new")
		wait(wsReplyTimeout)
		r.send(conn, notice("later", "later", ""))
		r.expectPlayed("later")
	})
}

func TestSummaryUpdates(t *testing.T) {
	bubble(t, "换歌不经过 HTTP，下一首配上同一份歌单", func(t *testing.T, r *room) {
		go r.Run(t.Context(), nil)
		r.sync("entry")
		handshake := take(t, "WebSocket 握手", r.handshakes)
		if handshake.query["features"][0] != "summary" {
			t.Errorf("握手参数为 %v", handshake.query)
		}
		handshake.reply <- response{}
		conn := take(t, "WebSocket 连接", handshake.socket)
		defer conn.CloseNow()
		r.sync("online")

		msg := notice("H1", "A", "B")
		summary := msg["summary"].(object)
		summary["singing"] = object{"id": "A", "title": "当前歌曲", "url": "BV-A", "addedBy": " 小明 "}
		summary["next"] = object{"id": "B", "title": "下一首", "url": "bilibili://video/BV1LS4MzKE8y?page=1"}
		r.send(conn, msg)
		r.expectPlayed("BV-A")
		r.Gate.Lock()
		song := *r.Gate.Song()
		r.Gate.Unlock()
		if song.Title != "当前歌曲" || song.AddedBy != "小明" {
			t.Errorf("当前歌曲为 %+v", song)
		}
		if state := r.State(); state.Queued != 2 || state.Sung != 4 {
			t.Errorf("房间状态为 %+v", state)
		}
		if next := r.advance(t.Context()); next == nil || next.URL != "BV1LS4MzKE8y-page1" {
			t.Errorf("下一首为 %+v", next)
		}
		if hash := r.expect("nextSong").body["idArrayHash"]; hash != "H1" {
			t.Errorf("用 %v 请求切歌", hash)
		}
	})

	bubble(t, "接替卡住的 HTTP 请求并清除错误", func(t *testing.T, r *room) {
		go r.Run(t.Context(), nil)
		r.sync("entry")
		conn := r.accept()
		stalled := r.expect("songListInfo")
		r.mu.Lock()
		r.state.SyncError = "上次同步失败"
		r.mu.Unlock()
		r.send(conn, notice("H1", "A", ""))
		r.expectPlayed("A")
		<-stalled.gone
		if message := r.State().SyncError; message != "" {
			t.Errorf("错误没有清除：%s", message)
		}
		r.expectSong("H1", "A")
	})

	bubble(t, "没有可用摘要时改用 HTTP", func(t *testing.T, r *room) {
		conn := r.online(nil)
		for id, msg := range map[string]object{
			"legacy":  {"type": "UPDATE", "hash": "legacy"},
			"missing": {"type": "UPDATE", "hash": "missing", "summary": object{"next": nil, "queuedCount": 0, "sungCount": 0}},
			"invalid": {"type": "UPDATE", "hash": "invalid", "summary": object{"singing": object{"id": "A"}, "next": nil, "queuedCount": 0, "sungCount": 0}},
		} {
			r.send(conn, msg)
			r.sync(id)
		}
		// 旧版点歌台对自己的歌单变化也会通知，已同步过的不必再请求。
		r.send(conn, object{"type": "UPDATE", "hash": r.currentHash()})
		r.expectIdle()
	})

	// 摘要很频繁时仍要按时用 HTTP 核对；核对被摘要接替后，旧响应不能覆盖新歌，也不立即重发。
	bubble(t, "不推迟 HTTP 核对", func(t *testing.T, r *room) {
		conn := r.online(nil)
		go conn.Read(t.Context()) // 回应心跳
		for _, id := range []string{"A", "B"} {
			wait(12 * time.Second)
			r.send(conn, notice(id, id, ""))
			r.expectPlayed(id)
			r.expectIdle()
		}
		wait(6 * time.Second)
		poll := r.expect("songListInfo")
		r.send(conn, notice("C", "C", ""))
		r.expectPlayed("C")
		<-poll.gone
		wait(2 * time.Second)
		r.expectIdle()
		r.expectSong("C", "C")
	})
}

// 通知可能积压，也可能在上一份应用期间到达；最后都要与最新一份一致。
func TestLatestSummaryWins(t *testing.T) {
	var played []string
	m := NewManager("http://room.example", "test", func(url string) { played = append(played, url) })
	receive := func(msg object) {
		var decoded message
		if err := json.Unmarshal(encode(t, msg), &decoded); err != nil {
			t.Fatal(err)
		}
		m.receiveUpdate(&decoded)
	}
	expect := func(hash, id string) {
		t.Helper()
		got := ""
		if song := m.Gate.Song(); song != nil {
			got = song.ID
		}
		if m.currentHash() != hash || got != id {
			t.Fatalf("歌单 %s 的当前歌曲是 %q，应为 %s 的 %q", m.currentHash(), got, hash, id)
		}
	}
	h0, h1 := notice("H0", "A", "B"), notice("H1", "B", "")
	receive(h0)
	m.applySummary(<-m.summaries)
	receive(h1)
	receive(h0)
	m.applySummary(<-m.summaries)
	expect("H0", "A")
	if len(played) != 1 {
		t.Fatalf("投屏了 %v", played)
	}

	// 下一首已被取走，迟到的同一份歌单不能让它再被切一次。
	m.next = nil
	receive(h0)
	m.applySummary(<-m.summaries)
	if m.next != nil {
		t.Fatalf("重复的歌单恢复了下一首 %+v", m.next)
	}

	// 已取出 H1 但还没有写入，此时房间又切回 H0。
	receive(h1)
	applying := <-m.summaries
	receive(h0)
	m.applySummary(applying)
	expect("H1", "B")
	m.applySummary(<-m.summaries)
	expect("H0", "A")

	// 房间清空时没有要起播的歌，也没有可提前换的下一首。
	count := len(played)
	receive(notice("H2", "", ""))
	m.applySummary(<-m.summaries)
	expect("H2", "")
	if len(played) != count || m.next != nil || m.State().Queued != 0 {
		t.Fatalf("清空后投屏了 %v，下一首 %+v，状态 %+v", played, m.next, m.State())
	}
}

func TestSyncFailures(t *testing.T) {
	bubble(t, "首次同步重试后提示用户", func(t *testing.T, r *room) {
		go r.Run(t.Context(), nil)
		for range fetchRetries {
			r.expect("songListInfo").reply <- unavailable
			wait(retryInterval)
		}
		if message := r.State().SyncError; message != "" {
			t.Errorf("还在重试时就提示：%s", message)
		}
		r.expect("songListInfo").reply <- unavailable
		wait(0)
		if message := r.State().SyncError; !strings.Contains(message, "503") {
			t.Errorf("提示为 %q", message)
		}
		wait(offlineSyncInterval)
		r.sync("recovered")
		if message := r.State().SyncError; message != "" {
			t.Errorf("恢复后仍提示：%s", message)
		}
	})

	// 手动刷新成功后，定时同步的失败次数重新计算。
	bubble(t, "定时同步连续失败才提示", func(t *testing.T, r *room) {
		for _, failures := range []int{failureThreshold - 1, failureThreshold} {
			for count := 1; count <= failures; count++ {
				go r.syncHTTP(t.Context(), false)
				r.expect("songListInfo").reply <- unavailable
				wait(0)
				if message := r.State().SyncError; (message != "") != (count == failureThreshold) {
					t.Errorf("第 %d 次失败后提示为 %q", count, message)
				}
			}
			done := r.refresh()
			r.expect("songListInfo").reply <- unchanged
			if err := <-done; err != nil || r.State().SyncError != "" {
				t.Errorf("刷新结果为 %v，仍提示 %q", err, r.State().SyncError)
			}
		}
	})

	bubble(t, "失败后的下一次同步仍会换歌", func(t *testing.T, r *room) {
		for _, reply := range []response{list("H0", "A"), unavailable, list("H1", "B")} {
			go r.syncHTTP(t.Context(), false)
			r.expect("songListInfo").reply <- reply
			if reply != unavailable {
				var song struct {
					List struct{ Singing songJSON }
				}
				json.Unmarshal([]byte(reply.body), &song)
				r.expectPlayed(song.List.Singing.URL)
			}
			r.expectIdle()
		}
	})
}

func TestRefresh(t *testing.T) {
	bubble(t, "接替卡住的定时同步", func(t *testing.T, r *room) {
		go r.syncHTTP(t.Context(), false)
		stalled := r.expect("songListInfo")
		done := r.refresh()
		r.expect("songListInfo").reply <- unavailable
		<-stalled.gone
		// 只请求一次，失败由调用方提示，不算后台同步失败。
		if err := <-done; err == nil || !strings.Contains(err.Error(), "503") {
			t.Errorf("刷新结果为 %v", err)
		}
		if r.State().SyncError != "" || r.failures != 0 {
			t.Errorf("状态为 %+v，失败 %d 次", r.State(), r.failures)
		}
		r.expectIdle()
	})

	bubble(t, "不等后台重试", func(t *testing.T, r *room) {
		go r.Run(t.Context(), nil)
		r.expect("songListInfo").reply <- unavailable
		wait(retryInterval / 2)
		done := r.refresh()
		r.expect("songListInfo").reply <- list("H1", "B")
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		r.expectPlayed("B")
		wait(retryInterval)
		r.expectIdle()
	})

	bubble(t, "取消排队后不再中止后台同步", func(t *testing.T, r *room) {
		if err := r.syncing.Lock(t.Context()); err != nil {
			t.Fatal(err)
		}
		done := background(func() error { return r.Refresh(cancelled(t)) })
		if err := <-done; err == nil {
			t.Fatal("取消后刷新成功了")
		}
		r.syncing.Unlock()
		go r.syncHTTP(t.Context(), false)
		r.sync("H1")
	})
}

func TestPollingMode(t *testing.T) {
	t.Setenv("KTV_SYNC_MODE", "polling")
	bubble(t, "只用 HTTP", func(t *testing.T, r *room) {
		remote := NewRemote(nil, true)
		go r.Run(t.Context(), remote)
		r.sync("A")
		wait(pollingInterval)
		r.sync("B")
		if len(r.handshakes) != 0 {
			t.Error("轮询模式建立了 WebSocket 连接")
		}
		if err := remote.SetEnabled(t.Context(), true); err == nil {
			t.Error("轮询模式不能启用网页遥控，应当报错")
		}
	})
}

func readFrame(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	_, data, err := conn.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
