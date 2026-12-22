package bilibili

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"karamas/core/bilibili"
	"karamas/core/config"
	"karamas/core/upstream"
)

const (
	devicesEndpoint = bilibili.APIHost + "/x/tv/projection/devices"
	maxReplyBytes   = 1 << 20
)

// Device 一台在线的投屏设备，JSON 字段名与页面约定一致。
type Device struct {
	Name  string `json:"name"`
	Brand string `json:"brand"`
	Model string `json:"model"`
	BUVID string `json:"buvid"`
}

// Devices 查询账号下在线的投屏设备。
func Devices(ctx context.Context, session *bilibili.Session) ([]Device, error) {
	started := time.Now()
	status := ""
	// 请求地址里有 access_key，错误不带地址。
	fail := func(stage string, err error) error {
		return fmt.Errorf("[Bilibili] 获取设备列表失败：步骤=%s，请求=GET %s，耗时=%dms，超时设置=%dms%s，错误=%w",
			stage, devicesEndpoint, time.Since(started).Milliseconds(), config.APITimeout.Milliseconds(), status, upstream.StripURL(err))
	}
	query := bilibili.Encode(url.Values{"access_key": {session.AccessToken}, "appkey": {bilibili.AppKey}})
	req, err := bilibili.NewTVRequest(ctx, devicesEndpoint+"?"+query, "")
	if err != nil {
		return nil, fail("发送请求", err)
	}
	resp, err := bilibili.Client.Do(req)
	if err != nil {
		return nil, fail("发送请求", err)
	}
	defer resp.Body.Close()
	status = fmt.Sprintf("，HTTP=%d", resp.StatusCode)
	body, err := upstream.ReadBody(resp.Body, maxReplyBytes)
	if err != nil {
		return nil, fail("读取响应", err)
	}
	var reply struct {
		reply
		Data struct {
			Devices []json.RawMessage `json:"devices"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		return nil, fail("解析JSON响应", err)
	}
	if reply.Code != nil && *reply.Code != 0 {
		message := reply.text("unknown error")
		kind := "api error"
		if lower := strings.ToLower(message); *reply.Code == -101 || strings.Contains(message, "未登录") ||
			strings.Contains(lower, "access_key") || strings.Contains(lower, "token") {
			kind = "auth expired"
		}
		return nil, fmt.Errorf("%s: code=%d, message=%s", kind, *reply.Code, message)
	}
	if reply.Data.Devices == nil {
		return nil, errors.New("no devices array")
	}
	devices := make([]Device, 0, len(reply.Data.Devices))
	for _, item := range reply.Data.Devices {
		var d struct{ Name, Brand, Model, BUVID *string }
		// 信息不全的设备无法展示或投送。
		if json.Unmarshal(item, &d) != nil || d.Name == nil || d.Brand == nil || d.Model == nil || d.BUVID == nil {
			continue
		}
		devices = append(devices, Device{*d.Name, *d.Brand, *d.Model, *d.BUVID})
	}
	return devices, nil
}

// reply 接口响应的公共部分。
type reply struct {
	Code    *int64 `json:"code"`
	Message string `json:"message"`
	Msg     string `json:"msg"`
}

func (r reply) text(fallback string) string { return cmp.Or(r.Message, r.Msg, fallback) }
