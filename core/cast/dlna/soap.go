package dlna

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"karamas/core/cast"
	"karamas/core/config"
	"karamas/core/lan"
	"karamas/core/log"
	"karamas/core/upstream"
	"karamas/core/xmltree"
)

var logger = log.New("DLNA")

const (
	// 候选控制路径逐个尝试，单次期限短于首选路径。
	fallbackTimeout = 1500 * time.Millisecond
	maxSOAPBytes    = 1 << 20
)

// 描述中的控制路径不可用时依次尝试。有的设备给出的路径缺少开头的斜杠。
var fallbackPaths = []string{
	"/_urn:schemas-upnp-org:service:AVTransport_control",
	"/AVTransport/control",
	"/upnp/control/AVTransport",
	"/control/AVTransport",
}

var xmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")

// transportError 连不上设备或读响应失败，换同一设备的控制路径没有帮助。
type transportError struct{ error }

// call 一次 SOAP 动作，args 为依次排列的参数名和值，值由 envelope 转义。
type call struct {
	service string
	action  string
	args    []string
	// retry 只在等待响应头超时时重发。
	retry bool
}

func (c call) envelope() []byte {
	var args strings.Builder
	for pair := range slices.Chunk(c.args, 2) {
		fmt.Fprintf(&args, "<%s>%s</%s>", pair[0], xmlEscaper.Replace(pair[1]), pair[0])
	}
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/" xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:%s xmlns:u="%s">%s</u:%[1]s></s:Body></s:Envelope>`, c.action, c.service, args.String())
}

func (c call) fail(at, stage, detail string) error {
	err := fmt.Errorf("[DLNA] %s失败：步骤=%s，端点=%s，%s", c.action, stage, at, detail)
	logger.Warnf("%v", err)
	return err
}

// send 向一个端点发送动作并返回响应字段。timeout 覆盖单次请求从建连到读完响应。
func (c call) send(ctx context.Context, at string, timeout time.Duration) (map[string]string, error) {
	envelope := c.envelope()
	logger.Tracef("UPnP Action -> url=%s SOAPAction=\"%s#%s\"", at, c.service, c.action)
	type pending struct {
		*http.Response
		cancel context.CancelFunc
	}
	post := func(ctx context.Context) (pending, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, at, bytes.NewReader(envelope))
		if err != nil {
			cancel()
			return pending{}, err
		}
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
		req.Header.Set("User-Agent", "")
		// 直接写入以保留大小写，部分设备按原样匹配。
		req.Header["SOAPAction"] = []string{fmt.Sprintf(`"%s#%s"`, c.service, c.action)}
		// 声明请求可以重复发送：复用的连接在设备回应前断开时，标准库会用新连接重发。
		// 值为空时不会发给设备。
		req.Header["Idempotency-Key"] = []string{}
		resp, err := lan.Client.Do(req)
		if err != nil {
			cancel()
			return pending{}, upstream.StripURL(err)
		}
		return pending{resp, cancel}, nil
	}
	var resp pending
	var err error
	if c.retry {
		resp, err = cast.RetryRequest(ctx, fmt.Sprintf("[DLNA] 发送 %s：端点=%s", c.action, at), post)
	} else {
		resp, err = post(ctx)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, transportError{context.Cause(ctx)}
		}
		detail := err.Error()
		if upstream.IsTimeout(err) {
			detail = "等待响应头超时"
		}
		return nil, transportError{c.fail(at, "发送SOAP请求", detail)}
	}
	defer resp.cancel()
	defer resp.Body.Close()
	body, err := upstream.ReadBody(resp.Body, maxSOAPBytes)
	if err != nil {
		if ctx.Err() != nil {
			return nil, transportError{context.Cause(ctx)}
		}
		return nil, transportError{c.fail(at, "读取SOAP响应", fmt.Sprintf("HTTP=%d，错误=%v", resp.StatusCode, err))}
	}
	logger.Tracef("UPnP Action <- url=%s HTTP=%d body=%s", at, resp.StatusCode, body)
	if resp.StatusCode != http.StatusOK {
		return nil, c.fail(at, "设备响应", describeFault(resp.StatusCode, body))
	}
	fields, err := parseResponse(body, c.action)
	if err != nil {
		return nil, c.fail(at, "解析SOAP响应", fmt.Sprintf("HTTP=200，错误=%v", err))
	}
	return fields, nil
}

// parseResponse 读取对应动作响应的直接子字段。
func parseResponse(body []byte, action string) (map[string]string, error) {
	root, err := xmltree.Parse(body)
	if err != nil {
		return nil, err
	}
	content := root.Child("Body")
	if content == nil {
		return nil, errors.New("SOAP 响应缺少 Body")
	}
	response := content.Child(action + "Response")
	if response == nil {
		return nil, errors.New("SOAP 响应缺少对应的 action 响应")
	}
	fields := make(map[string]string, len(response.Children))
	for _, n := range response.Children {
		fields[n.Name()] = n.Text()
	}
	return fields, nil
}

func describeFault(status int, body []byte) string {
	summary := fmt.Sprintf("HTTP=%d", status)
	if len(bytes.TrimSpace(body)) == 0 {
		return summary + "，响应体为空"
	}
	root, err := xmltree.Parse(body)
	if err != nil {
		return summary
	}
	fault := root.Find("Fault")
	if fault == nil {
		return summary
	}
	first := func(fallback string, names ...string) string {
		for _, name := range names {
			if text := fault.Find(name).Text(); text != "" {
				return text
			}
		}
		return fallback
	}
	return fmt.Sprintf("%s，SOAP错误=%s %s", summary, first("未知", "errorCode"), first("未提供说明", "errorDescription", "faultstring"))
}

// service 按名称查找服务，不限版本；设备声明了多个版本时优先用版本 1。
func (d *Device) service(name string) *service {
	prefix := "urn:schemas-upnp-org:service:" + name + ":"
	var found *service
	for _, s := range d.services {
		if s.kind == prefix+"1" {
			return s
		}
		if found == nil && strings.HasPrefix(s.kind, prefix) {
			found = s
		}
	}
	return found
}

type controlEndpoint struct {
	url     string
	timeout time.Duration
}

// controlEndpoints 返回候选控制地址，靠前的先试。common 是描述里没有写、但常见的控制路径。
func (d *Device) controlEndpoints(s *service, common []string) ([]controlEndpoint, error) {
	location, err := url.Parse(d.Location)
	if err != nil || location.Host == "" {
		return nil, errors.New("无法解析设备描述地址")
	}
	var endpoints []controlEndpoint
	add := func(at string, timeout time.Duration) {
		if !slices.ContainsFunc(endpoints, func(e controlEndpoint) bool { return e.url == at }) {
			endpoints = append(endpoints, controlEndpoint{at, timeout})
		}
	}
	origin := location.Scheme + "://" + location.Host
	var resolved *url.URL
	if u, err := url.Parse(s.controlURL); err == nil && u.IsAbs() && u.Host != "" {
		add(s.controlURL, config.SOAPTimeout)
		add(origin+u.RequestURI(), config.SOAPTimeout)
	} else {
		// 相对地址本应以 URLBase 或描述地址为基准，但有的设备要按根目录访问，两种都试。
		add(origin+"/"+strings.TrimPrefix(s.controlURL, "/"), config.SOAPTimeout)
		if resolved = d.resolve(location, s.controlURL); resolved != nil {
			add(origin+resolved.RequestURI(), config.SOAPTimeout)
		}
	}
	for _, path := range common {
		add(origin+path, fallbackTimeout)
	}
	if resolved != nil {
		// URLBase 的主机可能是过期地址或 localhost，照用会把命令发给别的设备，所以只取它的端口。
		// 端口也可能连不上，放在最后才不会挡住其他地址。
		host := strings.TrimSuffix(location.Host, ":"+location.Port())
		if port := resolved.Port(); port != "" {
			host += ":" + port
		}
		add(resolved.Scheme+"://"+host+resolved.RequestURI(), config.SOAPTimeout)
	}
	return endpoints, nil
}

// resolve 以 URLBase 为基准解析相对地址，没有可用的 URLBase 时以描述地址为基准；无法解析时返回 nil。
func (d *Device) resolve(location *url.URL, ref string) *url.URL {
	base := location
	if u, err := url.Parse(d.urlBase); err == nil && u.Scheme == "http" && u.Host != "" {
		base = u
	}
	u, err := base.Parse(ref)
	if err != nil || u.Host == "" {
		// 以 urn: 之类开头的路径会被当成其他协议。
		u, err = base.Parse("./" + ref)
	}
	if err != nil {
		return nil
	}
	return u
}

// invoke 向候选地址依次发送动作，设备拒绝时才换下一个。成功过的地址会记住，之后只用它。
func (d *Device) invoke(ctx context.Context, s *service, common []string, c call) (map[string]string, error) {
	var endpoints []controlEndpoint
	if at := s.working.Load(); at != nil {
		endpoints = []controlEndpoint{*at}
	} else {
		var err error
		if endpoints, err = d.controlEndpoints(s, common); err != nil {
			return nil, err
		}
	}
	var first error
	for _, at := range endpoints {
		fields, err := c.send(ctx, at.url, at.timeout)
		if err == nil {
			s.working.Store(&controlEndpoint{at.url, config.SOAPTimeout})
			return fields, nil
		}
		if t, ok := errors.AsType[transportError](err); ok {
			return nil, t.error
		}
		if len(endpoints) == 1 {
			return nil, err
		}
		if first == nil {
			first = err
		}
		logger.Debugf("[DLNA] %s端点失败，尝试下一个候选：端点=%s", c.action, at.url)
	}
	err := fmt.Errorf("[DLNA] %s失败：所有控制端点均失败；首个失败原因=%w", c.action, first)
	logger.Warnf("%v", err)
	return nil, err
}

// transport 发送 AVTransport 动作。描述中的控制地址不可用时，还会尝试常见的控制路径。
func (d *Device) transport(ctx context.Context, action string, retry bool, args ...string) (map[string]string, error) {
	s := d.service("AVTransport")
	if s == nil {
		return nil, errors.New("设备不支持AVTransport服务")
	}
	return d.invoke(ctx, s, fallbackPaths, call{s.kind, action, append([]string{"InstanceID", "0"}, args...), retry})
}

// rendering 发送 RenderingControl 动作，只使用描述中的控制地址。
func (d *Device) rendering(ctx context.Context, action string, args ...string) (map[string]string, error) {
	s := d.service("RenderingControl")
	if s == nil {
		return nil, errors.New("设备不支持RenderingControl服务")
	}
	return d.invoke(ctx, s, nil, call{s.kind, action, append([]string{"InstanceID", "0", "Channel", "Master"}, args...), false})
}
