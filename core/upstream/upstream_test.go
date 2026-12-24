package upstream

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// CDN 重定向后仍须保留来源鉴权和 Range，否则分轨媒体会返回 403。
func TestRedirectPreservesSourceHeadersAndRange(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/media", http.StatusFound)
			return
		}
		if got := r.Header.Get("Referer"); got != bilibiliReferer {
			t.Errorf("Referer = %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != defaultUserAgent {
			t.Errorf("User-Agent = %q", got)
		}
		if got := r.Header.Get("Range"); got != "bytes=4-7" {
			t.Errorf("Range = %q", got)
		}
		w.Header().Set("Content-Range", "bytes 4-7/12")
		w.WriteHeader(http.StatusPartialContent)
		io.WriteString(w, "data")
	}))
	defer server.Close()
	data, err := FetchRange(t.Context(), server.URL+"/redirect?token=private", Range{4, 8}, 12, bilibiliReferer)
	if err != nil || string(data) != "data" {
		t.Fatalf("data = %q, err = %v", data, err)
	}
}

func TestYouTubeHeadersApplyOnlyToGoogleVideoHosts(t *testing.T) {
	for url, youtube := range map[string]bool{
		"https://rr1.googlevideo.com/videoplayback": true,
		"https://googlevideo.com/videoplayback":     true,
		"https://upos.bilivideo.com/video":          false,
		"https://googlevideo.com.evil.test/video":   false,
		"invalid": false,
	} {
		referer, agent := bilibiliReferer, defaultUserAgent
		if youtube {
			referer, agent = youtubeReferer, VisionOSUserAgent
		}
		if Referer(url) != referer || UserAgent(url) != agent {
			t.Errorf("%s：Referer = %q, User-Agent = %q", url, Referer(url), UserAgent(url))
		}
	}
}

// 分片服务忽略 Range 时可以截取完整响应，MP4 轨道仍须严格按范围返回。
func TestWholeResponsesAreAcceptedOnlyForSegments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/short" {
			w.Header().Set("Content-Range", "bytes 2-5/10")
			w.WriteHeader(http.StatusPartialContent)
			io.WriteString(w, "23")
			return
		}
		io.WriteString(w, "0123456789")
	}))
	defer server.Close()
	data, err := FetchSegmentRange(t.Context(), server.URL, Range{2, 6}, 10, "https://example.test/")
	if err != nil || string(data) != "2345" {
		t.Fatalf("data = %q, err = %v", data, err)
	}
	if _, err := FetchRange(t.Context(), server.URL, Range{2, 6}, 10, bilibiliReferer); !errors.Is(err, ErrInvalid) {
		t.Fatalf("应拒绝忽略 Range 的响应：%v", err)
	}
	if _, err := FetchRange(t.Context(), server.URL+"/short", Range{2, 6}, 10, bilibiliReferer); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("应报告响应不完整：%v", err)
	}
}

func TestRequestErrorsDoNotExposeSignedURLs(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := FetchRange(ctx, "https://upos.bilivideo.com/video?sign=secret", Range{0, 1}, 2, bilibiliReferer)
	if err == nil || strings.Contains(err.Error(), "secret") || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
