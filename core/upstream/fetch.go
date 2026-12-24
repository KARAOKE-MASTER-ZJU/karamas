package upstream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// StatusError 上游返回了非成功状态。
type StatusError struct {
	Action string
	Code   int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s：HTTP %d %s", e.Action, e.Code, http.StatusText(e.Code))
}

// ErrInvalid 标记上游内容不符合约定，换地址或重试前应先判断这一类错误。
var ErrInvalid = errors.New("媒体内容无效")

type invalidError struct{ message string }

func (e *invalidError) Error() string        { return e.message }
func (e *invalidError) Is(target error) bool { return target == ErrInvalid }

// Invalid 创建带说明的内容错误，errors.Is(err, ErrInvalid) 成立。
func Invalid(format string, args ...any) error {
	return &invalidError{fmt.Sprintf(format, args...)}
}

// ResolveURL 以 base 解析媒体地址，只接受不带账号信息的 HTTP(S) 地址。
func ResolveURL(base *url.URL, value string) (*url.URL, error) {
	u, err := base.Parse(value)
	if err != nil {
		return nil, Invalid("媒体地址无效")
	}
	if u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, Invalid("媒体地址必须使用 HTTP 或 HTTPS")
	}
	return u, nil
}

// Origin 返回地址的来源，形如 https://example.com/，用作通用链接的 Referer。
func Origin(u *url.URL) string { return u.Scheme + "://" + u.Host + "/" }

// Fetch 完整下载页面、清单或单个分片，返回重定向后的地址。响应超过 limit 时报错；错误不带上游查询参数。
func Fetch(ctx context.Context, u *url.URL, referer string, limit int64) (*url.URL, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, nil, Invalid("媒体地址无效")
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("Referer", referer)
	resp, err := Client.Do(req)
	if err != nil {
		return nil, nil, StripURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, nil, &StatusError{"读取媒体失败", resp.StatusCode}
	}
	body, err := ReadBody(resp.Body, limit)
	return resp.Request.URL, body, err
}

// ReadBody 读取完整响应体，超过 limit 时报错。
func ReadBody(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, StripURL(err)
	}
	if int64(len(body)) > limit {
		return nil, Invalid("媒体响应超过大小限制")
	}
	return body, nil
}

// Range 左闭右开的字节范围。
type Range struct{ Start, End int64 }

func (r Range) Len() int64 { return r.End - r.Start }

// Header 返回 Range 请求头的值。
func (r Range) Header() string { return fmt.Sprintf("bytes=%d-%d", r.Start, r.End-1) }

// ContentRange 返回上游应当回应的 Content-Range。
func (r Range) ContentRange(total int64) string {
	return fmt.Sprintf("bytes %d-%d/%d", r.Start, r.End-1, total)
}

const maxRangeBytes = 16 << 20

// FetchRange 严格读取指定范围，拒绝忽略 Range、文件大小不一致和不完整的响应。
func FetchRange(ctx context.Context, rawURL string, r Range, total int64, referer string) ([]byte, error) {
	return fetchRange(ctx, rawURL, r, total, referer, false)
}

// FetchSegmentRange 与 FetchRange 相同，但兼容只提供完整分片的 HLS 服务：
// 上游返回 200 且长度与 total 一致时，从完整响应中截取所需范围。
func FetchSegmentRange(ctx context.Context, rawURL string, r Range, total int64, referer string) ([]byte, error) {
	return fetchRange(ctx, rawURL, r, total, referer, true)
}

// FetchSized 读取长度未知的文件的指定范围，同时返回文件总长；范围超出文件时只读到末尾。
func FetchSized(ctx context.Context, rawURL string, r Range, referer string) (data []byte, total int64, err error) {
	if r.Start < 0 || r.Len() <= 0 || r.Len() > maxRangeBytes {
		return nil, 0, Invalid("读取范围无效：%d-%d", r.Start, r.End)
	}
	ctx, cancel := context.WithTimeout(ctx, rangeTimeout)
	defer cancel()
	resp, err := requestRange(ctx, rawURL, r, referer)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, 0, &StatusError{"读取媒体失败", resp.StatusCode}
	}
	_, size, _ := strings.Cut(resp.Header.Get("Content-Range"), "/")
	total, _ = strconv.ParseInt(size, 10, 64)
	r.End = min(r.End, total)
	if resp.StatusCode != http.StatusPartialContent || r.Len() <= 0 || resp.Header.Get("Content-Range") != r.ContentRange(total) {
		return nil, 0, rangeIgnored(resp)
	}
	data, err = readExactly(resp.Body, r.Len())
	return data, total, err
}

const rangeTimeout = 10 * time.Second

func requestRange(ctx context.Context, rawURL string, r Range, referer string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, Invalid("媒体地址无效")
	}
	req.Header.Set("User-Agent", UserAgent(rawURL))
	req.Header.Set("Referer", referer)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", r.Header())
	resp, err := Client.Do(req)
	return resp, StripURL(err)
}

func rangeIgnored(resp *http.Response) error {
	return Invalid("上游没有按请求的范围返回（HTTP %d，Content-Range %s）", resp.StatusCode, strconv.Quote(resp.Header.Get("Content-Range")))
}

// readExactly 读取整个响应体，长度必须正好为 n。
func readExactly(body io.Reader, n int64) ([]byte, error) {
	data := make([]byte, n)
	if _, err := io.ReadFull(body, data); err != nil {
		return nil, truncated(err)
	}
	// 多出的数据说明声明的范围不可信。
	if extra, _ := io.CopyN(io.Discard, body, 1); extra != 0 {
		return nil, Invalid("上游返回的数据超出请求范围")
	}
	return data, nil
}

func fetchRange(ctx context.Context, rawURL string, r Range, total int64, referer string, acceptWhole bool) ([]byte, error) {
	if r.Start < 0 || r.Start >= r.End || r.End > total || r.Len() > maxRangeBytes {
		return nil, Invalid("读取范围无效：%d-%d/%d", r.Start, r.End, total)
	}
	ctx, cancel := context.WithTimeout(ctx, rangeTimeout)
	defer cancel()
	resp, err := requestRange(ctx, rawURL, r, referer)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	expected := r.ContentRange(total)
	switch {
	case resp.StatusCode/100 != 2:
		return nil, &StatusError{"读取 " + expected + " 失败", resp.StatusCode}
	case resp.StatusCode == http.StatusPartialContent && resp.Header.Get("Content-Range") == expected:
		return readExactly(resp.Body, r.Len())
	case acceptWhole && resp.StatusCode == http.StatusOK && resp.ContentLength == total:
		if _, err := io.CopyN(io.Discard, resp.Body, r.Start); err != nil {
			return nil, truncated(err)
		}
		data := make([]byte, r.Len())
		if _, err := io.ReadFull(resp.Body, data); err != nil {
			return nil, truncated(err)
		}
		return data, nil
	default:
		return nil, rangeIgnored(resp)
	}
}

func truncated(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("上游数据不完整：%w", io.ErrUnexpectedEOF)
	}
	return StripURL(err)
}

var utf8BOM = []byte("\xef\xbb\xbf")

// TrimBOM 去掉文本开头的 UTF-8 BOM。
func TrimBOM(b []byte) []byte { return bytes.TrimPrefix(b, utf8BOM) }
