package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"unicode"

	"karamas/core/media/hls"
	"karamas/core/media/session"
	"karamas/core/media/virtualfile"
	"karamas/core/upstream"
)

// ServeHTTP 只提供当前会话的媒体。旧会话的地址返回 410，设备重试也不能把已切走的歌曲换回来。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 只使用 TCP 对端地址，转发请求头不能作为设备身份。
	remote, _ := netip.ParseAddrPort(r.RemoteAddr)
	peer := remote.Addr().Unmap()
	resource, tokened := s.Sessions.Resource(strings.TrimPrefix(r.URL.Path, "/"))
	if s.deviceOnly() && peer != s.device && !(tokened && s.forward.admits(peer)) {
		// 令牌匹配说明对方拿着本次投屏发出的地址，只记资源部分，不记令牌。
		target := "地址令牌=匹配，资源=" + logField(resource)
		if !tokened {
			target = "地址令牌=不匹配，路径=" + logField(r.URL.Path)
		}
		logger.Warnf("拒绝非连接设备访问媒体代理：来源=%s，连接设备=%s，方法=%s，%s", peer, s.device, r.Method, target)
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if !tokened {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	// 被来源检查拦下的请求不算，只有设备真正能用的访问才说明它连得到本机。
	s.Sessions.Fetch.Record()

	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Range, If-Range")
	h.Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Accept-Ranges")
	current, name := s.Sessions.Find(resource)
	switch {
	case current == nil:
		w.WriteHeader(http.StatusGone)
	case r.Method == http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		ctx, cancel := current.Bind(r.Context())
		defer cancel()
		if err := serveMedia(w, r.WithContext(ctx), current, resource, name); err != nil {
			fail(w, r, current, err)
		}
	default:
		h.Set("Allow", "GET, HEAD, OPTIONS")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) deviceOnly() bool { return s.Settings == nil || s.Settings.DeviceOnly() }

// startedError 响应头发出后的失败，只能中断连接，让设备知道内容不完整。
type startedError struct{ error }

func fail(w http.ResponseWriter, r *http.Request, current *session.Session, err error) {
	if started, ok := errors.AsType[startedError](err); ok {
		if r.Context().Err() == nil && !current.Stopped() {
			logger.Debugf("媒体响应中断: generation=%d, error=%v", current.Generation(), started.error)
		}
		panic(http.ErrAbortHandler)
	}
	switch {
	case current.Stopped(), errors.Is(err, hls.ErrExpired):
		w.WriteHeader(http.StatusGone)
	case r.Context().Err() != nil:
		// 设备已断开，不需要答复。
	default:
		logger.Errorf("媒体请求失败: generation=%d, error=%v", current.Generation(), err)
		http.Error(w, err.Error(), http.StatusBadGateway)
	}
}

func serveMedia(w http.ResponseWriter, r *http.Request, current *session.Session, resource, name string) error {
	media, err := current.Prepare(r.Context())
	if err != nil {
		return err
	}
	if media.Player() != session.PlayerHLS && resource != current.Path() {
		w.WriteHeader(http.StatusNotFound)
		return nil
	}
	item, err := media.Resource(r.Context(), name)
	if err != nil {
		return err
	}
	switch item := item.(type) {
	case session.Playlist:
		w.Header().Set("Content-Type", session.MIMEHLS)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Length", strconv.Itoa(len(item)))
		if r.Method == http.MethodGet {
			io.WriteString(w, string(item))
		}
		return nil
	case *session.Content:
		return serveContent(w, r, fmt.Sprintf(`"ktv-%d"`, current.Generation()), item)
	case *session.Remote:
		return serveRemote(w, r, item)
	default:
		return fmt.Errorf("未知的媒体资源类型 %T", item)
	}
}

// parseRange 按 Range 请求头确定响应范围和状态码。格式不支持或包含多个范围时返回完整内容，不能给出错误的单段 206。
func parseRange(value string, size int64) (r upstream.Range, status int) {
	full := upstream.Range{End: size}
	first, last, ok := strings.Cut(strings.TrimPrefix(value, "bytes="), "-")
	if !strings.HasPrefix(value, "bytes=") || !ok {
		return full, http.StatusOK
	}
	number := func(s string) (int64, bool) {
		n, err := strconv.ParseUint(s, 10, 64)
		return int64(min(n, math.MaxInt64)), err == nil
	}
	if first == "" {
		n, ok := number(last)
		switch {
		case !ok:
			return full, http.StatusOK
		case n == 0 || size == 0:
			return full, http.StatusRequestedRangeNotSatisfiable
		}
		return upstream.Range{Start: max(size-n, 0), End: size}, http.StatusPartialContent
	}
	start, ok := number(first)
	end := size - 1
	if ok && last != "" {
		if end, ok = number(last); end < start {
			ok = false
		}
	}
	switch {
	case !ok:
		return full, http.StatusOK
	case start >= size:
		return full, http.StatusRequestedRangeNotSatisfiable
	}
	return upstream.Range{Start: start, End: min(end, size-1) + 1}, http.StatusPartialContent
}

func matchesETag(header, etag string) bool {
	for tag := range strings.SplitSeq(header, ",") {
		if tag = strings.TrimPrefix(strings.TrimSpace(tag), "W/"); tag == etag || tag == "*" {
			return true
		}
	}
	return false
}

func serveContent(w http.ResponseWriter, r *http.Request, etag string, c *session.Content) error {
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("Accept-Ranges", "bytes")
	if matchesETag(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	requested, status := upstream.Range{End: c.Size}, http.StatusOK
	if ifRange := r.Header.Get("If-Range"); r.Method == http.MethodGet && (ifRange == "" || ifRange == etag) {
		requested, status = parseRange(r.Header.Get("Range"), c.Size)
	}
	switch status {
	case http.StatusRequestedRangeNotSatisfiable:
		h.Set("Content-Range", fmt.Sprintf("bytes */%d", c.Size))
		w.WriteHeader(status)
		return nil
	case http.StatusPartialContent:
		h.Set("Content-Range", requested.ContentRange(c.Size))
	}
	h.Set("Content-Type", c.MIME)
	h.Set("Content-Length", strconv.FormatInt(requested.Len(), 10))
	// 按 DLNA 规范的大小写写入，部分设备按原样匹配。
	h["transferMode.dlna.org"] = []string{"Streaming"}
	h["contentFeatures.dlna.org"] = []string{"DLNA.ORG_OP=01;DLNA.ORG_CI=0"}
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return nil
	}
	ctx := r.Context()
	if c.Open != nil {
		opened, done := c.Open(ctx)
		defer done()
		ctx = opened
	}
	return streamContent(ctx, w, status, c, requested)
}

const (
	// 首段较小，让设备尽快收到数据；之后逐段加倍，减少交织样本的读取次数。
	firstChunk = 128 << 10
	maxChunk   = 1 << 20
)

// streamContent 按顺序输出 requested，写出一段的同时读取下一段。首段读取失败时响应头尚未发出。
func streamContent(ctx context.Context, w http.ResponseWriter, status int, c *session.Content, requested upstream.Range) error {
	type chunk struct {
		data []byte
		err  error
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	chunks := make(chan chunk, 1)
	go func() {
		defer close(chunks)
		size := int64(firstChunk)
		for offset := requested.Start; offset < requested.End; {
			data := make([]byte, min(size, requested.End-offset))
			err := c.ReadAt(ctx, data, offset)
			select {
			case chunks <- chunk{data, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
			offset += int64(len(data))
			size = min(size*2, maxChunk)
		}
	}()
	started := false
	for {
		var next chunk
		var ok bool
		select {
		case next, ok = <-chunks:
		case <-ctx.Done():
			next, ok = chunk{err: context.Cause(ctx)}, true
		}
		if !ok {
			if !started {
				w.WriteHeader(status)
			}
			return nil
		}
		if next.err != nil {
			// 定位后旧响应被中断时，即使还没开始输出也直接断开，设备会按新位置重新请求。
			if started || ctx.Err() != nil {
				return startedError{next.err}
			}
			return next.err
		}
		if !started {
			started = true
			w.WriteHeader(status)
		}
		if _, err := w.Write(next.data); err != nil {
			return startedError{err}
		}
	}
}

// 只转发媒体相关的响应头，不转发上游的 Cookie 和重定向目标。
var forwardedHeaders = []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"}

// serveRemote 把请求转给上游，保留 Range 和上游的状态码。
func serveRemote(w http.ResponseWriter, r *http.Request, remote *session.Remote) error {
	req, err := http.NewRequestWithContext(r.Context(), r.Method, remote.URL, nil)
	if err != nil {
		return errors.New("媒体地址无效")
	}
	req.Header.Set("User-Agent", upstream.UserAgent(remote.URL))
	req.Header.Set("Referer", remote.Referer)
	req.Header.Set("Accept-Encoding", "identity")
	// 调整声音偏移要从分片开头核对轨道，由本机截取所需范围。
	delayed := remote.Delay != nil && r.Method == http.MethodGet
	for _, name := range []string{"Range", "If-Range"} {
		if value := r.Header.Get(name); value != "" && !delayed {
			req.Header.Set(name, value)
		}
	}
	resp, err := upstream.Client.Do(req)
	if err != nil {
		return upstream.StripURL(err)
	}
	defer resp.Body.Close()
	if delayed && resp.StatusCode == http.StatusOK {
		return serveDelayed(w, r, resp, remote.Delay)
	}
	h := w.Header()
	for _, name := range forwardedHeaders {
		if value := resp.Header.Get(name); value != "" {
			h.Set(name, value)
		}
	}
	if resp.ContentLength >= 0 && h.Get("Accept-Ranges") == "" {
		// 部分设备靠这个响应头判断能不能定位。
		h.Set("Accept-Ranges", "bytes")
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return nil
	}
	// 直播流没有长度，逐块送出，不等缓冲区填满。
	flush := func() error { return nil }
	if resp.ContentLength < 0 {
		flush = http.NewResponseController(w).Flush
	}
	buffer := make([]byte, 64<<10)
	for {
		n, err := resp.Body.Read(buffer)
		if n > 0 {
			if _, writeErr := w.Write(buffer[:n]); writeErr != nil {
				return startedError{writeErr}
			}
			if flushErr := flush(); flushErr != nil {
				return startedError{flushErr}
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return startedError{upstream.StripURL(err)}
		}
	}
}

// serveDelayed 输出调整过声音偏移的 TS 分片，长度与上游相同。
func serveDelayed(w http.ResponseWriter, r *http.Request, resp *http.Response, delay *hls.TSDelay) error {
	h := w.Header()
	h.Set("Content-Type", virtualfile.MIMETS)
	h.Set("Cache-Control", "no-store")
	total := resp.ContentLength
	requested, status := upstream.Range{End: math.MaxInt64}, http.StatusOK
	if total >= 0 {
		requested.End = total
		if r.Header.Get("If-Range") == "" {
			requested, status = parseRange(r.Header.Get("Range"), total)
		}
		h.Set("Accept-Ranges", "bytes")
		switch status {
		case http.StatusRequestedRangeNotSatisfiable:
			h.Set("Content-Range", fmt.Sprintf("bytes */%d", total))
			w.WriteHeader(status)
			return nil
		case http.StatusPartialContent:
			h.Set("Content-Range", requested.ContentRange(total))
		}
	}
	body, err := delay.Stream(resp.Body)
	if err != nil {
		return err
	}
	if total >= 0 {
		h.Set("Content-Length", strconv.FormatInt(requested.Len(), 10))
	}
	w.WriteHeader(status)
	if _, err := io.CopyN(io.Discard, body, requested.Start); err != nil {
		return startedError{upstream.StripURL(err)}
	}
	if _, err := io.Copy(w, io.LimitReader(body, requested.Len())); err != nil {
		return startedError{upstream.StripURL(err)}
	}
	return nil
}

// logField 请求路径来自外部，写日志前去掉控制字符并截断。
func logField(value string) string {
	out := make([]rune, 0, 200)
	for _, c := range value {
		if len(out) == cap(out) {
			break
		}
		if !unicode.IsControl(c) {
			out = append(out, c)
		}
	}
	return string(out)
}
