package bilibili

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"karamas/core/model"
	"karamas/core/upstream"
)

// serve 把 B 站接口和媒体 CDN 的请求都交给内存服务。
func serve(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	transport := httptest.NewTestServer(t, handler).Client().Transport
	api, media := Client.Transport, upstream.Client.Transport
	Client.Transport, upstream.Client.Transport = transport, transport
	t.Cleanup(func() { Client.Transport, upstream.Client.Transport = api, media })
}

func TestVideoLinksShareOneSongKey(t *testing.T) {
	for input, want := range map[string]string{
		"BV1LS4MzKE8y":                                          "BV1LS4MzKE8y-page0",
		"BV1LS4MzKE8y-page3":                                    "BV1LS4MzKE8y-page3",
		"bilibili://video/BV1LS4MzKE8y?page=1":                  "BV1LS4MzKE8y-page1",
		"bilibili://video/BV1LS4MzKE8y?p=2":                     "BV1LS4MzKE8y-page1",
		"https://www.bilibili.com/video/BV1LS4MzKE8y/?p=2&t=30": "BV1LS4MzKE8y-page1",
		"http://M.bilibili.com/video/BV1LS4MzKE8y":              "BV1LS4MzKE8y-page0",
	} {
		if v, err := ParseVideo(input); err != nil || v.String() != want {
			t.Errorf("%s 解析为 %v（%v），应为 %s", input, v, err, want)
		}
	}
	for _, input := range []string{
		"", "BV1LS4MzKE8", "BV1LS4MzKE8y-pagex", "av170001",
		"https://www.bilibili.com.example/video/BV1LS4MzKE8y",
		"https://www.bilibili.com/bangumi/play/ep1",
		"https://www.bilibili.com/video/BV1LS4MzKE8y?p=0",
		"bilibili://live/BV1LS4MzKE8y",
	} {
		if v, err := ParseVideo(input); err == nil {
			t.Errorf("%q 不应解析为 %v", input, v)
		}
	}
}

func TestBVIDConvertsToAID(t *testing.T) {
	for bvid, aid := range map[string]uint64{"BV17x411w7KC": 170001, "BV1GJ411x7h7": 80433022} {
		if got := (Video{BVID: bvid}).AID(); got != aid {
			t.Errorf("%s = av%d，应为 av%d", bvid, got, aid)
		}
	}
}

func dashTrack(id, codecID int, codecs, name string) map[string]any {
	return map[string]any{
		"id": id, "codecid": codecID, "codecs": codecs, "bandwidth": 1000,
		"base_url":     "https://primary.example/" + name,
		"backup_url":   []string{"https://backup.example/" + name},
		"segment_base": map[string]any{"initialization": "0-15", "index_range": "16-59"},
	}
}

func parsePlayURL(t *testing.T, value any) *playURL {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	data := new(playURL)
	if err := json.Unmarshal(body, data); err != nil {
		t.Fatal(err)
	}
	return data
}

// 重新取源必须保留音视频编码和轨道身份，否则原清单的 Range 会指向另一份媒体。
func TestRefreshedTracksKeepTheOriginalRepresentationAndBackups(t *testing.T) {
	avc, hevc := dashTrack(80, 7, "avc1.640033", "avc"), dashTrack(80, 12, "hev1.1.6.L120.90", "hevc")
	source := trackSource{bvid: "BV1NTWn6aEoY", cid: 123, qn: model.P1080, id: 80, codecID: 7}
	fresh, err := source.find(parsePlayURL(t, map[string]any{"dash": map[string]any{"video": []any{hevc, avc}}}))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"https://primary.example/avc", "https://backup.example/avc"}; !slices.Equal(fresh.URLs, want) {
		t.Errorf("URLs = %v", fresh.URLs)
	}
	if fresh.Refresh == nil {
		t.Error("刷新后的轨道不能再次刷新")
	}
	if _, err := source.find(parsePlayURL(t, map[string]any{"dash": map[string]any{"video": []any{hevc}}})); err == nil {
		t.Error("原轨道消失后不应换用其他编码")
	}
}

// 主 CDN 不可用时改用备用地址；HLS 保留全部地址；接口返回的 MP4 不是选中的档位时补取一次。
func TestResolveMediaFallsBackAcrossCDNsAndQualities(t *testing.T) {
	var mp4Requests []string
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		reply := func(data any) { json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data}) }
		switch {
		case r.URL.Path == "/x/player/pagelist":
			reply([]any{map[string]any{"page": 1, "cid": 9, "duration": 60}})
		case r.URL.Path == "/x/player/playurl" && query.Get("platform") == "html5":
			qn := query.Get("qn")
			mp4Requests = append(mp4Requests, qn)
			quality := 16
			if qn == "64" {
				quality = 64
			}
			reply(map[string]any{
				"format": "mp4", "quality": quality, "accept_quality": []int{64, 16},
				"durl": []any{map[string]any{"url": "https://primary.example/mp4", "backup_url": []string{"https://backup.example/mp4"}}},
			})
		case r.URL.Path == "/x/player/playurl":
			reply(map[string]any{
				"accept_quality": []int{80, 64},
				"dash": map[string]any{
					"video": []any{dashTrack(80, 12, "hev1.1.6.L120.90", "hevc"), dashTrack(80, 7, "avc1.640033", "avc")},
					"audio": []any{dashTrack(30280, 0, "mp4a.40.2", "audio")},
				},
			})
		case r.Host == "backup.example" && r.Header.Get("Range") == "bytes=0-0":
			w.Header().Set("Content-Range", "bytes 0-0/100")
			w.WriteHeader(http.StatusPartialContent)
			io.WriteString(w, "x")
		default:
			http.Error(w, "forbidden", http.StatusForbidden)
		}
	})
	video := Video{BVID: "BV1NTWn6aEoY"}
	media, err := ResolveMedia(t.Context(), video, model.Choice{Quality: model.P1080, Format: model.DASH}, []model.Format{model.MP4, model.DASH})
	if err != nil {
		t.Fatal(err)
	}
	if media.VideoURL != "https://backup.example/avc" || media.AudioURL != "https://backup.example/audio" {
		t.Errorf("分轨地址 = %s、%s", media.VideoURL, media.AudioURL)
	}
	if media.Tracks == nil || media.Tracks.Video.URLs[0] != media.VideoURL {
		t.Errorf("HLS 轨道没有沿用选定的 CDN：%+v", media.Tracks)
	}
	media, err = ResolveMedia(t.Context(), video, model.Choice{Quality: model.P1080, Format: model.HLS}, []model.Format{model.HLS})
	if err != nil || media.Tracks.Video.URLs[0] != "https://primary.example/avc" || len(media.Tracks.Video.URLs) != 2 {
		t.Errorf("HLS 应保留全部地址：%+v，err = %v", media, err)
	}
	mp4Requests = nil
	media, err = ResolveMedia(t.Context(), video, model.Choice{Quality: model.P1080, Format: model.MP4}, []model.Format{model.MP4})
	if err != nil || media.Choice.Quality != model.P720 || media.URL != "https://backup.example/mp4" {
		t.Errorf("MP4 取源结果：%+v，err = %v", media, err)
	}
	if !slices.Equal(mp4Requests, []string{"80", "64"}) {
		t.Errorf("MP4 查询的档位：%v", mp4Requests)
	}
}

// DASH 查询失败时仍列出能播放的 MP4；都不能播放时报告 DASH 的错误。
func TestMediaQualitiesSurviveDASHFailure(t *testing.T) {
	const mp4 = `{"code":0,"data":{"format":"mp4","quality":64,"accept_quality":[80,64],
		"support_formats":[{"quality":80,"format":"flv"},{"quality":64,"format":"mp4720"}],
		"durl":[{"url":"https://media.example/a.mp4"}]}}`
	for name, tc := range map[string]struct {
		mp4       string
		available bool
	}{
		"MP4 可用":    {mp4, true},
		"MP4 是分段文件": {strings.Replace(mp4, `"durl":[`, `"durl":[{"url":"https://media.example/b.mp4"},`, 1), false},
		"MP4 也失败":   {`{"code":-500,"message":"MP4 查询失败"}`, false},
	} {
		serve(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/x/player/pagelist":
				io.WriteString(w, `{"code":0,"data":[{"page":1,"cid":9,"duration":60}]}`)
			case r.URL.Query().Get("platform") == "html5":
				io.WriteString(w, tc.mp4)
			default:
				io.WriteString(w, `{"code":-352,"message":"DASH 查询失败"}`)
			}
		})
		items, err := MediaQualities(t.Context(), "BV1NTWn6aEoY")
		if !tc.available {
			if err == nil || !strings.Contains(err.Error(), "DASH 查询失败") {
				t.Errorf("%s：得到 %+v，%v", name, items, err)
			}
			continue
		}
		var playable []model.MediaQuality
		for _, item := range items {
			if len(item.Formats) > 0 {
				playable = append(playable, item)
			}
		}
		if err != nil || len(playable) != 1 || playable[0].QN != 64 || !slices.Equal(playable[0].Formats, []model.Format{model.MP4}) {
			t.Errorf("%s：得到 %+v，%v", name, items, err)
		}
	}
}

// 用户扫码确认前的查询可能断网或返回未确认，都不应结束登录。
func TestLoginSurvivesNetworkErrorsUntilConfirmedOrExpired(t *testing.T) {
	for _, confirmed := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			polls := 0
			serve(t, func(w http.ResponseWriter, r *http.Request) {
				if r.FormValue("buvid") != "sender" || r.FormValue("sign") == "" {
					t.Errorf("登录参数不完整：%v", r.Form)
				}
				if strings.HasSuffix(r.URL.Path, "/auth_code") {
					io.WriteString(w, `{"code":0,"data":{"url":"https://example.test/qr","auth_code":"code"}}`)
					return
				}
				switch polls++; {
				case polls == 1:
					panic(http.ErrAbortHandler)
				case polls == 2 || !confirmed:
					io.WriteString(w, `{"code":86039,"message":"二维码尚未确认"}`)
				default:
					fmt.Fprintf(w, `{"code":0,"data":{"mid":7,"token_info":{"access_token":"token-%s","expires_in":60}}}`, r.FormValue("auth_code"))
				}
			})
			started := time.Now()
			session, err := Login(t.Context(), "sender", func(string) {})
			if !confirmed {
				if err != errQRExpired || time.Since(started) != qrValidity {
					t.Errorf("err = %v，耗时 %v", err, time.Since(started))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if session.AccessToken != "token-code" || session.MID != 7 || *session.ExpiresAt != time.Now().Unix()+60 {
				t.Errorf("session = %+v", session)
			}
		})
	}
}

// 访问真实接口，发布前手动运行：KARAMAS_NETWORK_TEST=1 go test -run Network ./core/...
func TestNetworkAnonymous1080DASH(t *testing.T) {
	if os.Getenv("KARAMAS_NETWORK_TEST") == "" {
		t.Skip("需要访问 B 站")
	}
	media, err := ResolveMedia(t.Context(), Video{BVID: "BV1dqj16aECG"}, model.Choice{Quality: model.P1080, Format: model.DASH}, []model.Format{model.MP4, model.DASH})
	if err != nil {
		t.Fatal(err)
	}
	if media.Choice != (model.Choice{Quality: model.P1080, Format: model.DASH}) || media.Tracks == nil {
		t.Errorf("匿名 1080P 取源结果：%+v", media)
	}
	items, err := MediaQualities(t.Context(), "BV1dqj16aECG")
	t.Logf("%+v %v", items, err)
}
