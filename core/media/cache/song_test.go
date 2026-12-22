package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"karamas/core/media/virtualfile"
)

func tempRoot(t *testing.T) string {
	t.Helper()
	if err := SetRoot(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	dir, _ := Root()
	return dir
}

type origin struct {
	*httptest.Server
	requests atomic.Int64
}

// serve 按 Range 返回 data。before 在写响应前运行，可用来阻塞。
func serve(t *testing.T, data []byte, status int, before func(*http.Request)) *origin {
	o := &origin{}
	o.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.requests.Add(1)
		if before != nil {
			before(r)
		}
		var start, end int
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.WriteHeader(status)
		_, _ = w.Write(data[start : end+1])
	}))
	t.Cleanup(o.Close)
	return o
}

func open(t *testing.T, o *origin, size, block int64, limit int) *Song {
	t.Helper()
	s, err := newSong([]virtualfile.Source{{URL: o.URL + "/media", Size: size}}, "", block, limit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func read(ctx context.Context, s *Song, start, end int64) ([]byte, error) {
	data := make([]byte, end-start)
	return data, s.Read(ctx, virtualfile.Span{Offset: start, Data: data})
}

func pattern(n int) []byte {
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(i % 251)
	}
	return data
}

func TestInterruptingOldStreamsKeepsNewStreamsActive(t *testing.T) {
	tempRoot(t)
	s := open(t, serve(t, []byte("0123456789"), 206, nil), 10, blockBytes, 1)
	old, doneOld := s.OpenStream(t.Context())
	defer doneOld()
	interrupt := s.MarkStreams()
	current, doneCurrent := s.OpenStream(t.Context())
	defer doneCurrent()
	interrupt()
	if old.Err() == nil {
		t.Error("旧响应流应当中断")
	}
	if current.Err() != nil {
		t.Error("之后建立的响应流不应中断")
	}
	s.Close()
	<-current.Done()
}

func TestConcurrentReadsShareDownloadAndCleanUp(t *testing.T) {
	dir := tempRoot(t)
	o := serve(t, []byte("0123456789"), 206, nil)
	s := open(t, o, 10, blockBytes, 2)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if data, err := read(t.Context(), s, 2, 7); err != nil || string(data) != "23456" {
				t.Errorf("读到 %q，错误=%v", data, err)
			}
		})
	}
	wg.Wait()
	if n := o.requests.Load(); n != 1 {
		t.Errorf("同一块下载了 %d 次", n)
	}
	s.Close()
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("缓存文件没有清理：%v，错误=%v", entries, err)
	}
}

func TestCrossBlockReadsRespectDiskCapacity(t *testing.T) {
	tempRoot(t)
	const block = 1 << 10
	data := pattern(3*block + 7)
	s := open(t, serve(t, data, 206, nil), int64(len(data)), block, 1)
	for _, r := range [][2]int64{{block - 3, block + 5}, {2 * block, 2*block + 10}, {0, 10}, {3 * block, 3*block + 7}} {
		got, err := read(t.Context(), s, r[0], r[1])
		if err != nil || !bytes.Equal(got, data[r[0]:r[1]]) {
			t.Errorf("读取 %v 得到 %v，错误=%v", r, got, err)
		}
	}
	info, err := s.file.Stat()
	if err != nil || info.Size() > block {
		t.Errorf("缓存占用 %d 字节，错误=%v", info.Size(), err)
	}
}

func TestCloseInterruptsDownloadAndRejectsLaterReads(t *testing.T) {
	dir := tempRoot(t)
	started := make(chan struct{})
	s := open(t, serve(t, []byte("0123456789"), 206, func(r *http.Request) {
		close(started)
		<-r.Context().Done()
	}), 10, blockBytes, 1)
	result := make(chan error)
	go func() {
		_, err := read(context.Background(), s, 0, 10)
		result <- err
	}()
	<-started
	s.Close()
	if err := <-result; !errors.Is(err, ErrClosed) {
		t.Errorf("进行中的读取返回 %v", err)
	}
	if _, err := read(t.Context(), s, 0, 1); !errors.Is(err, ErrClosed) {
		t.Errorf("关闭后的读取返回 %v", err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if entries, _ := os.ReadDir(dir); len(entries) == 0 {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("缓存文件没有清理：%v", entries)
		}
	}
}

// 最后一个读取者离开时取消下载；随后的读取重新请求，不能得到上一次的取消错误。
func TestAbandonedDownloadIsRetriedForNewReader(t *testing.T) {
	tempRoot(t)
	started, closed := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	o := serve(t, []byte("0123456789"), 206, func(r *http.Request) {
		if first.CompareAndSwap(false, true) {
			close(started)
			<-r.Context().Done()
			close(closed)
		}
	})
	s := open(t, o, 10, blockBytes, 1)
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-started
		cancel()
	}()
	if _, err := read(ctx, s, 0, 5); !errors.Is(err, context.Canceled) {
		t.Errorf("取消的读取返回 %v", err)
	}
	if data, err := read(t.Context(), s, 0, 5); err != nil || string(data) != "01234" {
		t.Errorf("读到 %q，错误=%v", data, err)
	}
	<-closed
}

func TestIgnoredRangeIsNeverCached(t *testing.T) {
	tempRoot(t)
	o := serve(t, []byte("0123456789"), 200, nil)
	s := open(t, o, 10, blockBytes, 1)
	for want := int64(1); want <= 2; want++ {
		if _, err := read(t.Context(), s, 0, 5); err == nil {
			t.Error("忽略 Range 的响应应当报错")
		}
		if n := o.requests.Load(); n != want {
			t.Errorf("请求了 %d 次，应为 %d 次", n, want)
		}
	}
}

// 两个请求都到达后才放行，串行读取会一直等待。
func TestReadSpanningBlocksDownloadsConcurrently(t *testing.T) {
	tempRoot(t)
	const block = 1 << 10
	var arrived sync.WaitGroup
	arrived.Add(2)
	data := pattern(2 * block)
	s := open(t, serve(t, data, 206, func(*http.Request) {
		arrived.Done()
		arrived.Wait()
	}), int64(len(data)), block, 4)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if got, err := read(ctx, s, 0, int64(len(data))); err != nil || !bytes.Equal(got, data) {
		t.Errorf("读取失败：%v", err)
	}
}
