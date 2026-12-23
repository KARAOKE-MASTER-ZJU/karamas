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
	avTransport      = "urn:schemas-upnp-org:service:AVTransport:1"
	renderingControl = "urn:schemas-upnp-org:service:RenderingControl:1"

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

func (d *Device) service(kind string) *service {
	i := slices.IndexFunc(d.services, func(s service) bool { return s.kind == kind })
	if i < 0 {
		return nil
	}
	return &d.services[i]
}

// controlEndpoints 返回首选控制地址；描述给出完整地址时，另附同一路径在描述地址所在主机上的地址。
func (d *Device) controlEndpoints(s *service) ([]string, error) {
	base, err := url.Parse(d.Location)
	if err != nil || base.Host == "" {
		return nil, errors.New("无法解析设备描述地址")
	}
	onHost := func(path string) string {
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		return base.Scheme + "://" + base.Host + path
	}
	if u, err := url.Parse(s.controlURL); err == nil && u.IsAbs() && u.Host != "" {
		return slices.Compact([]string{s.controlURL, onHost(u.RequestURI())}), nil
	}
	return []string{onHost(s.controlURL)}, nil
}

// transport 发送 AVTransport 动作。设备拒绝首选控制地址时，再尝试常见的控制路径。
func (d *Device) transport(ctx context.Context, action string, retry bool, args ...string) (map[string]string, error) {
	s := d.service(avTransport)
	if s == nil {
		return nil, errors.New("设备不支持AVTransport服务")
	}
	endpoints, err := d.controlEndpoints(s)
	if err != nil {
		return nil, err
	}
	primary := len(endpoints)
	base, _ := url.Parse(d.Location)
	for _, path := range fallbackPaths {
		if at := base.Scheme + "://" + base.Host + path; !slices.Contains(endpoints, at) {
			endpoints = append(endpoints, at)
		}
	}
	c := call{avTransport, action, append([]string{"InstanceID", "0"}, args...), retry}
	var first error
	for i, at := range endpoints {
		timeout := config.SOAPTimeout
		if i >= primary {
			timeout = fallbackTimeout
		}
		fields, err := c.send(ctx, at, timeout)
		if err == nil {
			return fields, nil
		}
		if t, ok := errors.AsType[transportError](err); ok {
			return nil, t.error
		}
		if first == nil {
			first = err
		}
		logger.Debugf("[DLNA] %s端点失败，尝试下一个候选：端点=%s", action, at)
	}
	err = fmt.Errorf("[DLNA] %s失败：所有控制端点均失败；首个失败原因=%w", action, first)
	logger.Warnf("%v", err)
	return nil, err
}

// rendering 发送 RenderingControl 动作，只使用描述中的控制地址。
func (d *Device) rendering(ctx context.Context, action string, args ...string) (map[string]string, error) {
	s := d.service(renderingControl)
	if s == nil {
		return nil, errors.New("设备不支持RenderingControl服务")
	}
	endpoints, err := d.controlEndpoints(s)
	if err != nil {
		return nil, err
	}
	c := call{renderingControl, action, append([]string{"InstanceID", "0", "Channel", "Master"}, args...), false}
	return c.send(ctx, endpoints[0], config.SOAPTimeout)
}
