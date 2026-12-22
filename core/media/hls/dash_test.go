package hls

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"karamas/core/upstream"
)

// sidxBox 生成 count 个 100 字节、5 秒的分段索引。
func sidxBox(count int) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(32+count*12))
	b = append(b, "sidx"...)
	for _, v := range []uint32{0, 1, 1000, 0, 0, uint32(count)} {
		b = binary.BigEndian.AppendUint32(b, v)
	}
	for range count {
		for _, v := range []uint32{100, 5000, 0x9000_0000} {
			b = binary.BigEndian.AppendUint32(b, v)
		}
	}
	return b
}

func newTestTrack(t *testing.T, url, codecs string, index int) *Track {
	t.Helper()
	track, ok := NewTrack(url, codecs, 1000, "0-15", fmt.Sprintf("16-%d", 16+index-1))
	if !ok {
		t.Fatal("轨道无效")
	}
	return track
}

// 索引读取失败后换用其他 CDN 仍须能开播；直连清单必须使用成功的地址，代理清单保留本机路径。
func TestPlaylistsUseWorkingCDNAfterIndexFailure(t *testing.T) {
	index := sidxBox(1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/primary" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if got := r.Header.Get("Range"); got != "bytes=16-59" {
			t.Errorf("Range = %s", got)
		}
		w.Header().Set("Content-Range", "bytes 16-59/160")
		w.WriteHeader(http.StatusPartialContent)
		w.Write(index)
	}))
	defer server.Close()
	backup := server.URL + "/backup"
	track := newTestTrack(t, server.URL+"/primary", "avc1.640033", len(index))
	track.URLs = append(track.URLs, backup)
	tracks := &Tracks{Video: track, Audio: track}

	proxy, err := PrepareTracks(t.Context(), tracks, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := proxy.Source("video.mp4").track.URLs[0]; got != backup {
		t.Errorf("代理应先使用成功的地址：%s", got)
	}
	if text, _ := proxy.Playlist("video.m3u8"); !strings.Contains(text, `URI="video.mp4"`) {
		t.Errorf("代理清单：\n%s", text)
	}
	direct, err := PrepareTracks(t.Context(), tracks, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := direct.Playlist("video.m3u8"); !strings.Contains(text, backup) || strings.Contains(text, "/primary") {
		t.Errorf("直连清单：\n%s", text)
	}
}

// 开播只读取分段索引，长视频也不逐片扫描；代理清单不能包含上游地址和鉴权参数。
func TestLongTracksPrepareFromIndexOnly(t *testing.T) {
	const count = 2048
	index := sidxBox(count)
	end := 16 + len(index)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Range"); got != fmt.Sprintf("bytes=16-%d", end-1) {
			t.Errorf("Range = %s", got)
		}
		if got := r.Header.Get("Referer"); got != "https://www.bilibili.com/" {
			t.Errorf("Referer = %s", got)
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 16-%d/%d", end-1, end+count*100))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(index)
	}))
	defer server.Close()
	tracks := &Tracks{
		Video: newTestTrack(t, server.URL+"/video?token=private", "avc1.640033", len(index)),
		Audio: newTestTrack(t, server.URL+"/audio?token=private", "mp4a.40.2", len(index)),
	}
	proxy, err := PrepareTracks(t.Context(), tracks, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"video", "audio"} {
		text, _ := proxy.Playlist(name + ".m3u8")
		if n := strings.Count(text, "#EXTINF:"); n != count {
			t.Errorf("%s 有 %d 个分片", name, n)
		}
		if !strings.Contains(text, `URI="`+name+`.mp4"`) || strings.Contains(text, "private") {
			t.Errorf("%s 清单未使用本机路径", name)
		}
	}
	direct, err := PrepareTracks(t.Context(), tracks, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := direct.Playlist("video.m3u8"); !strings.Contains(text, tracks.Video.URLs[0]) {
		t.Error("直连清单应使用上游地址")
	}
	if direct.Source("video.mp4") != nil {
		t.Error("直连时不提供本机代理")
	}
	if !strings.Contains(direct.RequestHeaders(), "Referer=") {
		t.Errorf("请求头选项 = %s", direct.RequestHeaders())
	}
}

// 地址过期后可以重新取源，但播放器已经拿到清单，轨道布局不能随之改变；失败也不能影响后续请求。
func TestExpiredURLsRefreshWithoutReplacingTrack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const expired, working = "https://expired.example/track", "https://fresh.example/track"
		load := func(_ context.Context, url string, _ bool) error {
			if url == expired {
				return &upstream.StatusError{Action: "读取失败", Code: http.StatusForbidden}
			}
			return nil
		}
		fresh := newTestTrack(t, working, "avc1.640033", 44)
		original := newTestTrack(t, expired, "avc1.640033", 44)
		original.Refresh = func(context.Context) (*Track, error) { return fresh, nil }
		track := *original
		if err := track.recover(t.Context(), 10*time.Second, load); err != nil || track.URLs[0] != working || track.Refresh == nil {
			t.Fatalf("应换用新地址：%v，err = %v", track.URLs, err)
		}

		fresh.Codecs = "hev1.1.6.L120.90"
		track = *original
		if err := track.recover(t.Context(), 10*time.Second, load); !errors.Is(err, upstream.ErrInvalid) {
			t.Errorf("应拒绝换成其他编码：%v", err)
		}
		if !slices.Equal(track.URLs, original.URLs) {
			t.Errorf("失败后地址被改为 %v", track.URLs)
		}
	})
}

// 播放器按固定偏移读取，断流后换线不能交付残缺或重复的字节。
func TestInterruptedReadsRecoverWithoutChangingBytes(t *testing.T) {
	data := make([]byte, 1000)
	for i := range data {
		data[i] = byte(i % 251)
	}
	copy(data[16:], sidxBox(8))
	interrupted := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
		primary := r.URL.Path == "/primary" && start != 16
		if primary && interrupted {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		if primary {
			interrupted = true
			w.Write(data[start : start+3])
			panic(http.ErrAbortHandler)
		}
		w.Write(data[start : end+1])
	}))
	defer server.Close()
	track := newTestTrack(t, server.URL+"/primary", "avc1.640033", len(sidxBox(8)))
	track.URLs = append(track.URLs, server.URL+"/backup")
	source, _, err := newSource(t.Context(), track, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := source.Read(t.Context(), upstream.Range{Start: 4, End: source.Size})
	if err != nil || !bytes.Equal(got, data[4:]) {
		t.Errorf("读到 %d 字节，err = %v", len(got), err)
	}
}
