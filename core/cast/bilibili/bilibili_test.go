package bilibili

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"karamas/core/bilibili"
	"karamas/core/cast"
	"karamas/core/model"
)

const song, secondPart = "BV1GJ411x7h7-page0", "BV1GJ411x7h7-page1"

func TestReportsKeepWorkingAfterBadAndStaleMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tv := newTV(t)
		tv.connect()
		stream := take(t, "广播连接", tv.streams)
		old := tv.playing(song)
		current := tv.playing(secondPart)
		early := state{command: cmdSeek, position: 90, playback: current}

		stream.reply("Subscribe", 999, 0)
		stream.report(early)
		stream.reply("Auth", stream.next("Auth").sequence, 0)
		var subscriptions []int64
		for _, topic := range []string{topicProj, topicProjCore} {
			f := stream.next("Subscribe")
			if f.typeURL != "type.googleapis.com/bilibili.broadcast.v1.TargetPath" || fields(t, f.body)[1] != topic {
				t.Fatalf("订阅 %+v，应为 %s", f, topic)
			}
			subscriptions = append(subscriptions, f.sequence)
		}

		// 两项订阅都得到确认前不接受回传，编号对不上的确认不算数。
		stream.report(early)
		stream.reply("Subscribe", 999, 0)
		stream.reply("Subscribe", subscriptions[1], 0)
		stream.report(early)
		tv.wantSnapshot(0, 100, true)
		stream.reply("Subscribe", subscriptions[0], 0)

		const aid = 80433022
		good := state{command: cmdSeek, position: 19, aid: aid, cid: 137649200, playback: current}
		stale, otherPart, otherVideo := good, good, good
		stale.playback, stale.position = old, 91
		otherPart.cid, otherPart.position = 137649199, 92
		otherVideo.aid, otherVideo.position = 1, 93
		projReply := func(body message) message {
			return message(nil).text(1, "type.googleapis.com/bilibili.broadcast.message.tv.ProjReply").nested(2, body)
		}
		for i, body := range []message{
			nil,
			projReply(message{0xff}),
			projReply(message{9<<3 | wireBytes, 100, '{'}),
			projReply(message(nil).number(1, 4).number(8, 94).text(9, "not json")),
			message(nil).text(1, "type.googleapis.com/bilibili.other").nested(2, good.encode()),
			projReply(stale.encode()),
			projReply(otherPart.encode()),
			projReply(otherVideo.encode()),
			projReply(good.encode()),
		} {
			tv.wantSnapshot(0, 100, true)
			options := message(nil).number(1, int64(i)+100).number(3, 1).text(5, "origin").number(7, 3)
			m := message(nil).nested(1, options).text(2, topicProjCore)
			if body != nil {
				m = m.nested(3, body)
			}
			stream.push <- m
			ack := stream.next("MessageAck")
			want := map[int]string{1: strconv.Itoa(i + 100), 2: "origin", 3: topicProjCore, 4: "3"}
			if got := fields(t, ack.body); !maps.Equal(got, want) {
				t.Errorf("确认消息 = %v，应为 %v", got, want)
			}
		}
		tv.wantSnapshot(19, 100, true)

		empty(t, "消息", stream.sent)
		time.Sleep(heartbeatInterval)
		stream.next("Heartbeat")
		time.Sleep(heartbeatInterval)
		stream.next("Heartbeat")
	})
}

// 电视上的操作要反映到本机，换歌后旧曲目的回传和播放结果都不能影响新曲目。
func TestTVOperationsUpdateOnlyTheCurrentSong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tv := newTV(t)
		tv.connect()
		stream := take(t, "广播连接", tv.streams)
		stream.subscribe()
		first := tv.playing(song)
		time.Sleep(5 * time.Second)
		tv.wantSnapshot(5, 180, true)

		stream.report(
			state{command: cmdSeek, position: 30, playback: first},
			state{command: cmdDuration, duration: 212393, playback: first},
			state{command: cmdPause, playback: first},
		)
		tv.wantSnapshot(30, 212, false)
		time.Sleep(10 * time.Second)
		tv.wantSnapshot(30, 212, false)

		// 暂停期间拖动进度不恢复计时，通知里省略的位置也不能把进度归零。
		stream.report(state{command: cmdSeek, position: 60, playback: first})
		tv.wantSnapshot(60, 212, false)
		time.Sleep(5 * time.Second)
		stream.report(state{command: cmdResume, playback: first})
		tv.wantSnapshot(60, 212, true)
		time.Sleep(3 * time.Second)
		tv.wantSnapshot(63, 212, true)
		stream.report(state{command: cmdStop, playback: first})
		tv.wantSnapshot(63, 212, false)

		// 新歌的命令还没有响应时，旧歌的命令失败。
		late, lateResult := tv.play(song)
		second := tv.playing(secondPart)
		late.reply <- `{"code":-1,"message":"失败"}`
		if err := take(t, "旧歌的结果", lateResult); err == nil {
			t.Error("旧歌的播放命令应当失败")
		}
		stream.report(
			state{command: cmdSeek, position: 200, duration: 900000, playback: first},
			state{command: cmdPause, playback: first},
		)
		tv.wantSnapshot(0, 100, true)
		stream.report(state{command: cmdSeek, position: 7, playback: second})
		tv.wantSnapshot(7, 100, true)
	})
}

// 本机操作立即生效，不等设备响应；之后以设备回传为准。
func TestLocalOperationsTakeEffectBeforeTheTVAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tv := newTV(t)
		tv.connect()
		stream := take(t, "广播连接", tv.streams)
		stream.subscribe()
		id := tv.playing(song)
		for _, step := range []struct {
			name    string
			run     func() error
			current int
			playing bool
		}{
			{"暂停", func() error { return tv.Pause(t.Context()) }, 0, false},
			{"定位", func() error { return tv.Seek(t.Context(), 42) }, 42, false},
			{"继续播放", func() error { return tv.Resume(t.Context()) }, 42, true},
		} {
			result := make(chan error, 1)
			go func() { result <- step.run() }()
			c := take(t, step.name, tv.commands)
			tv.wantSnapshot(step.current, 180, step.playing)
			c.reply <- played
			if err := take(t, step.name+"结果", result); err != nil {
				t.Error(err)
			}
		}
		stream.report(state{command: cmdPause, playback: id})
		tv.wantSnapshot(42, 180, false)
	})
}

// 广播只用于校正进度，连不上或迟迟没有订阅成功都不影响投屏。
func TestPlayingDoesNotWaitForTheBroadcast(t *testing.T) {
	for name, tc := range map[string]struct{ refused, failed, reported bool }{
		"订阅没有响应":     {},
		"广播连不上":      {refused: true},
		"播放失败":       {failed: true},
		"回传先于播放结果到达": {reported: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tv := newTV(t)
				tv.refuseStream = tc.refused
				tv.connect()
				var stream *stream
				if !tc.refused {
					stream = take(t, "广播连接", tv.streams)
				}
				if tc.reported {
					stream.subscribe()
				}
				started := time.Now()
				c, result := tv.play(song)
				if c.id() == "" || c.form.Get("aid") != "80433022" || c.form.Get("cid") != "137649199" {
					t.Errorf("播放命令没有带上曲目和投屏编号：%v", c.form)
				}
				if _, ok := tv.Snapshot(); ok {
					t.Error("设备响应前已开始计时")
				}
				if tc.failed {
					c.reply <- `{"code":-101,"message":"账号未登录"}`
					if err := take(t, "播放结果", result); err == nil || !strings.Contains(err.Error(), "业务错误=-101") {
						t.Errorf("err = %v", err)
					}
					if progress, err := tv.Progress(t.Context()); progress != (cast.Progress{}) || err != nil {
						t.Errorf("播放失败后仍有进度：%+v，err = %v", progress, err)
					}
					go tv.Stop(t.Context())
					if c := take(t, "停止命令", tv.commands); c.id() != "" || c.form.Has("aid") {
						t.Errorf("后续命令仍带着没有投出去的曲目：%v", c.form)
					}
					return
				}
				if tc.reported {
					stream.report(
						state{command: cmdSeek, position: 37, duration: 212393, playback: c.id()},
						state{command: cmdPause, playback: c.id()},
					)
					synctest.Wait()
				}
				c.reply <- played
				if err := take(t, "播放结果", result); err != nil {
					t.Fatal(err)
				}
				if waited := time.Since(started); waited != 0 {
					t.Errorf("播放等待了 %v", waited)
				}
				if tc.reported {
					tv.wantSnapshot(37, 212, false)
				} else {
					tv.wantSnapshot(0, 180, true)
				}
			})
		})
	}
}

// 断流后不在后台反复重连，下次播放时才重新订阅；关闭后断开连接，也不再重连。
func TestBroadcastReconnectsOnTheNextSong(t *testing.T) {
	for name, lose := range map[string]func(*stream){
		"服务端断开": func(s *stream) { close(s.end) },
		"鉴权被拒绝": func(s *stream) { s.reply("Auth", s.next("Auth").sequence, -101) },
		"订阅超时": func(s *stream) {
			s.reply("Auth", s.next("Auth").sequence, 0)
			s.reply("Subscribe", s.next("Subscribe").sequence, 0)
			s.next("Subscribe")
			time.Sleep(startTimeout)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tv := newTV(t)
				tv.connect()
				lost := take(t, "广播连接", tv.streams)
				lose(lost)
				time.Sleep(time.Minute)
				for f := range lost.sent {
					if f.target == service+"Subscribe" {
						t.Errorf("断流前还发出了订阅：%+v", f)
					}
				}
				empty(t, "广播连接", tv.streams)

				id := tv.playing(song)
				stream := take(t, "重新建立的广播连接", tv.streams)
				if stream.remote == lost.remote {
					t.Error("重连沿用了断流的连接")
				}
				stream.subscribe()
				time.Sleep(time.Minute)
				stream.report(state{command: cmdSeek, position: 100, playback: id})
				tv.wantSnapshot(100, 180, true)
				tv.playing(song)
				empty(t, "广播连接", tv.streams)

				tv.Close()
				synctest.Wait()
				for range stream.sent {
				}
				tv.playing(song)
				empty(t, "广播连接", tv.streams)
			})
		})
	}
}

// 电视和广播服务按这些字段识别发送端和投屏会话。
func TestRequestsCarryTheSenderIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tv := newTV(t)
		tv.connect()
		header := take(t, "广播连接", tv.streams).header
		for name, want := range map[string]string{
			"Content-Type":        "application/grpc",
			"Te":                  "trailers",
			"Authorization":       "identify_v1 test-token",
			"Buvid":               "sender",
			"X-Bili-Mid":          "42",
			"X-Bili-Aurora-Eid":   "VVY",
			"X-Bili-Device-Bin":   "EIzWoQQaBnNlbmRlciIHYW5kcm9pZCoHYW5kcm9pZDIFcGhvbmU6BGJpbGk",
			"X-Bili-Metadata-Bin": "Cgp0ZXN0LXRva2VuEgdhbmRyb2lkGgVwaG9uZSCM1qEEKgRiaWxpMgZzZW5kZXI6B2FuZHJvaWQ",
			"X-Bili-Local-Bin":    "Ig1Bc2lhL1NoYW5naGFp",
			"X-Bili-Network-Bin":  "CAE",
		} {
			if got := header.Get(name); got != want {
				t.Errorf("%s = %q，应为 %q", name, got, want)
			}
		}

		run := func(name string, do func() error) *pendingCommand {
			t.Helper()
			result := make(chan error, 1)
			go func() { result <- do() }()
			c := take(t, name, tv.commands)
			c.reply <- played
			if err := take(t, name+"结果", result); err != nil {
				t.Error(err)
			}
			return c
		}
		ctx := t.Context()
		c := run("停止播放", func() error { return tv.Stop(ctx) })
		if _, ok := c.extra["bizSessionId"]; ok || c.form.Has("aid") || c.form.Has("cid") {
			t.Errorf("还没有投过歌曲，命令不应带曲目：%v", c.form)
		}
		if on, _ := tv.Danmaku(); on {
			t.Error("弹幕默认应关闭")
		}

		id := tv.playing(song)
		for _, tc := range []struct {
			name, command, seek string
			do                  func() error
			extra               map[string]any
		}{
			{"继续播放", "6", "0", func() error { return tv.Resume(ctx) }, nil},
			{"暂停", "5", "0", func() error { return tv.Pause(ctx) }, nil},
			{"停止播放", "7", "0", func() error { return tv.Stop(ctx) }, nil},
			{"定位", "4", "42", func() error { return tv.Seek(ctx, 42) }, nil},
			{"调高音量", "8", "0", func() error { return tv.ChangeVolume(ctx, 5) }, nil},
			{"调低音量", "12", "0", func() error { return tv.ChangeVolume(ctx, -5) }, nil},
			{"设置弹幕", "9", "0", func() error { return tv.SetDanmaku(ctx, true) }, map[string]any{"danmaku_switch": true}},
			{"设置清晰度", "10", "0", func() error { return tv.SetQuality(ctx, model.P4K) }, map[string]any{
				"qn": map[string]any{"currentQn": map[string]any{"quality": 120.0}, "userDesireQn": 0.0},
			}},
			{"播放歌曲", "1", "0", func() error { return tv.PlaySong(ctx, secondPart) }, map[string]any{
				"oid": 80433022.0, "danmaku_switch": true, "quality": 120.0,
			}},
		} {
			c := run(tc.name, tc.do)
			cid := "137649199"
			if tc.command == "1" {
				if cid = "137649200"; c.id() == id {
					t.Error("每次投屏应使用新的编号")
				}
				id = c.id()
			}
			for name, want := range map[string]string{
				"command": tc.command, "seek_ts": tc.seek, "aid": "80433022", "cid": cid, "access_key": "test-token",
				"appkey": bilibili.AppKey, "ott_buvid": "tv", "ts": strconv.FormatInt(time.Now().Unix(), 10),
				"video_type": "0", "room_id": "0", "mobi_app": "android", "platform": "android", "s_locale": "zh-Hans_CN",
				"device_info": `{"ott_build":108500,"ott_buvid":"tv","ott_mid":42,"ott_mobi_app":"android_tv_yst"}`,
			} {
				if got := c.form.Get(name); got != want {
					t.Errorf("%s：%s = %q，应为 %q", tc.name, name, got, want)
				}
			}
			extra := map[string]any{
				"accessKey": "test-token", "buvid": "sender", "autoNext": true, "biz_id": 0.0, "oid": 0.0,
				"userDesireSpeed": 1.0, "type": 0.0, "userVipInfo": 1.0, "bizSessionId": id,
			}
			maps.Copy(extra, tc.extra)
			if !reflect.DeepEqual(c.extra, extra) {
				t.Errorf("%s：extra = %v，应为 %v", tc.name, c.extra, extra)
			}
		}
	})
}

func TestCommandErrorsKeepStageStatusAndReason(t *testing.T) {
	for _, tc := range []struct {
		status, length int
		body           string
		want           []string
	}{
		{200, 0, `{"code":-101,"message":"账号未登录"}`, []string{"步骤=接口业务响应", "HTTP=200", "-101", "账号未登录"}},
		{500, 0, `{"code":-400,"msg":"参数错误"}`, []string{"步骤=接口业务响应", "HTTP=500", "-400", "参数错误"}},
		{502, 0, "bad gateway", []string{"步骤=解析JSON响应", "HTTP=502"}},
		{200, 100, "{", []string{"步骤=读取响应", "HTTP=200"}},
	} {
		synctest.Test(t, func(t *testing.T) {
			tv := newTV(t)
			tv.refuseStream = true
			serve(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.length > 0 {
					w.Header().Set("Content-Length", strconv.Itoa(tc.length))
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			tv.connect()
			err := tv.SetDanmaku(t.Context(), true)
			if err == nil {
				t.Fatal("命令应当失败")
			}
			for _, part := range append(tc.want, "[Bilibili] 设置弹幕：command=9，设备=tv，端点="+commandEndpoint) {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("错误 %q 缺少 %q", err, part)
				}
			}
			if strings.Contains(err.Error(), "test-token") {
				t.Errorf("错误里有登录凭据：%v", err)
			}
			if on, _ := tv.Danmaku(); on {
				t.Error("设备拒绝后不应记为已打开弹幕")
			}
		})
	}
}

func TestOnlyBilibiliSongsCanBeCast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tv := newTV(t)
		tv.connect()
		for _, song := range []string{"https://www.youtube.com/watch?v=dQw4w9WgXcQ", "BV123", ""} {
			if err := tv.PlaySong(t.Context(), song); err != cast.ErrUnsupported {
				t.Errorf("%q：err = %v", song, err)
			}
		}
		empty(t, "命令", tv.commands)
	})
}

func TestDevicesListsCompleteEntriesAndReportsExpiredLogin(t *testing.T) {
	session := &bilibili.Session{AccessToken: "test-token"}
	for _, tc := range []struct{ body, want, err string }{
		{`{"code":0,"data":{"devices":[
			{"name":"客厅","brand":"小米","model":"L75","buvid":"XY1","extra":1},
			{"name":"没有标识","brand":"小米","model":"L75"},
			{"name":7,"brand":"小米","model":"L75","buvid":"XY2"}]}}`,
			`[{"name":"客厅","brand":"小米","model":"L75","buvid":"XY1"}]`, ""},
		{`{"code":0,"data":{"devices":[]}}`, `[]`, ""},
		{`{"code":-101,"message":"账号未登录"}`, "", "auth expired: code=-101, message=账号未登录"},
		{`{"code":-101,"message":"-101"}`, "", "auth expired: code=-101, message=-101"},
		{`{"code":-3,"msg":"Invalid ACCESS_KEY"}`, "", "auth expired: code=-3, message=Invalid ACCESS_KEY"},
		{`{"code":-500,"message":"服务器错误"}`, "", "api error: code=-500, message=服务器错误"},
		{`{"code":0,"data":{}}`, "", "no devices array"},
		{``, "", "步骤=解析JSON响应"},
	} {
		serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/x/tv/projection/devices" || r.URL.RawQuery != "access_key=test-token&appkey="+bilibili.AppKey {
				t.Errorf("请求了 %s", r.URL)
			}
			io.WriteString(w, tc.body)
		})
		devices, err := Devices(t.Context(), session)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s：err = %v", tc.body, err)
			}
			continue
		}
		if got, _ := json.Marshal(devices); err != nil || string(got) != tc.want {
			t.Errorf("设备列表 = %s，err = %v", got, err)
		}
	}

	serve(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	if _, err := Devices(t.Context(), session); err == nil || strings.Contains(err.Error(), "test-token") {
		t.Errorf("断网时的错误为 %v", err)
	}
}
