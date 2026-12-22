package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"karamas/core/lan"
	"karamas/core/upstream"
)

const (
	requestTimeout = 5 * time.Second
	maxBodyBytes   = 2 << 20
)

// 发往网页和 HTTPS 设备的客户端；发往设备的 HTTP 请求使用 lan.Client。
var webClient, deviceClient = newClient(http.ProxyFromEnvironment), newClient(nil)

func newClient(proxy func(*http.Request) (*url.URL, error)) *http.Client {
	transport := upstream.NewTransport(requestTimeout, 90*time.Second)
	transport.Proxy = proxy
	return &http.Client{Transport: transport}
}

func parseURL(value string) (*url.URL, error) {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return nil, errors.New("请输入有效的 HTTP 或 HTTPS 地址")
	}
	return u, nil
}

// exchange 一次需要完整记录的请求。
type exchange struct {
	method string
	url    *url.URL
	// label 结果中显示的地址。
	label string
	// headers 依次为名称和值，按原样的大小写发送。
	headers []string
	body    string
	// device 发往投屏设备，不使用系统代理。
	device bool
	// headerOnly 耗时只计到收到响应头。
	headerOnly bool
}

// send 发出请求并记录实际内容，失败原因写入 Error。
func (e exchange) send(ctx context.Context) *Response {
	started := time.Now()
	r := &Response{Time: started.UnixMilli(), URL: e.label, Fields: map[string]string{}}
	ctx, cancel := context.WithTimeoutCause(ctx, requestTimeout, errors.New("请求超时"))
	defer cancel()
	if err := e.do(ctx, started, r); err != nil {
		if upstream.IsTimeout(err) {
			err = errors.New("请求超时")
		}
		r.fail(err)
	}
	if !e.headerOnly || r.Status == nil {
		r.ElapsedMS = time.Since(started).Milliseconds()
	}
	return r
}

// fail 记录错误，保留最先发生的一个。
func (r *Response) fail(err error) {
	if r.Error == nil {
		r.Error = new(err.Error())
	}
}

func (e exchange) do(ctx context.Context, started time.Time, r *Response) error {
	req, err := http.NewRequestWithContext(ctx, e.method, e.url.String(), strings.NewReader(e.body))
	if err != nil {
		return errors.New("请求地址无效")
	}
	headers := append([]string{"Accept", "*/*", "Accept-Encoding", "identity"}, e.headers...)
	var text strings.Builder
	fmt.Fprintf(&text, "%s %s\nHost: %s\n", e.method, e.url, e.url.Host)
	for pair := range slices.Chunk(headers, 2) {
		req.Header[pair[0]] = []string{pair[1]}
		fmt.Fprintf(&text, "%s: %s\n", pair[0], pair[1])
	}
	// 不发送 Go 默认的 User-Agent，保证记录与实际请求一致。
	req.Header.Set("User-Agent", "")
	if e.body != "" {
		fmt.Fprintf(&text, "Content-Length: %d\n\n%s", len(e.body), e.body)
	}
	r.Request = text.String()

	client := webClient
	if e.device {
		client = deviceClient
		if e.url.Scheme == "http" {
			client = lan.Client
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return upstream.StripURL(err)
	}
	defer resp.Body.Close()
	r.ElapsedMS = time.Since(started).Milliseconds()
	r.Status = &resp.StatusCode
	r.ResponseURL = new(resp.Request.URL.String())
	r.ResponseHeaders = responseHeaders(resp)
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err == nil && len(body) > maxBodyBytes {
		body, err = body[:maxBodyBytes], errors.New("响应超过 2 MiB")
	}
	r.Raw = strings.ToValidUTF8(string(body), "\uFFFD")
	return err
}

func responseHeaders(resp *http.Response) string {
	var text strings.Builder
	fmt.Fprintf(&text, "%s %s\n", resp.Proto, resp.Status)
	for _, name := range slices.Sorted(maps.Keys(resp.Header)) {
		for _, value := range resp.Header[name] {
			fmt.Fprintf(&text, "%s: %s\n", name, value)
		}
	}
	// 标准库把分块传输的标记移出了响应头。
	for _, value := range resp.TransferEncoding {
		fmt.Fprintf(&text, "Transfer-Encoding: %s\n", value)
	}
	return text.String()
}

// Latency 测量收到响应头所需的时间，device 表示目标是局域网设备。
func Latency(ctx context.Context, address string, device bool) (*Response, error) {
	u, err := parseURL(address)
	if err != nil {
		return nil, err
	}
	host := strings.TrimSuffix(u.Hostname(), ".")
	ip, _ := netip.ParseAddr(host)
	device = device || ip.IsLoopback() || strings.EqualFold(host, "localhost")
	return exchange{method: http.MethodGet, url: u, label: address, device: device, headerOnly: true}.send(ctx), nil
}
