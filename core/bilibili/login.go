package bilibili

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"karamas/core/upstream"
)

const (
	passportHost  = "https://passport.snm0516.aisee.tv"
	tvDeviceID    = "5R84Y6H5NB1VSDWTM9B2G56"
	qrValidity    = 180 * time.Second
	qrPoll        = 2 * time.Second
	tokenLifetime = 90 * 24 * time.Hour
)

var errQRExpired = errors.New("二维码已过期，请重新获取。")

func loginParams(buvid string) url.Values {
	return url.Values{
		"appkey":        {AppKey},
		"bili_local_id": {tvDeviceID},
		"build":         {"108500"},
		"buvid":         {buvid},
		"channel":       {"dangbei"},
		"device_id":     {tvDeviceID},
		"extend":        {`{"option":"4"}`},
		"local_id":      {buvid},
		"mobi_app":      {"android_tv_yst"},
		"platform":      {"android"},
		"statistics":    {`{"appId":"18","platform":"3","version":"108500"}`},
		"ts":            {timestamp()},
	}
}

type loginReply struct {
	Code    *int64 `json:"code"`
	Message string `json:"message"`
	Data    struct {
		URL       string `json:"url"`
		AuthCode  string `json:"auth_code"`
		MID       uint64 `json:"mid"`
		TokenInfo struct {
			AccessToken string `json:"access_token"`
			ExpiresIn   int64  `json:"expires_in"`
		} `json:"token_info"`
	} `json:"data"`
}

func (r *loginReply) is(code int64) bool { return r.Code != nil && *r.Code == code }

// login 提交一次登录请求。网络错误满足 errNetwork，可以稍后再试。
func login(ctx context.Context, path string, params url.Values) (*loginReply, error) {
	req, err := NewTVRequest(ctx, passportHost+path, sign(params))
	if err != nil {
		return nil, err
	}
	resp, err := Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w：%w", errNetwork, upstream.StripURL(err))
	}
	defer resp.Body.Close()
	body, err := upstream.ReadBody(resp.Body, maxResponseSize)
	if err != nil {
		return nil, fmt.Errorf("%w：%w", errNetwork, err)
	}
	reply := new(loginReply)
	if err := json.Unmarshal(body, reply); err != nil {
		return nil, fmt.Errorf("解析登录响应失败：%w", err)
	}
	return reply, nil
}

var errNetwork = errors.New("连接登录服务失败")

// Login 扫码登录。取得二维码后调用一次 onQR；ctx 取消时停止轮询。
func Login(ctx context.Context, buvid string, onQR func(url string)) (*Session, error) {
	reply, err := login(ctx, "/x/passport-tv-login/qrcode/auth_code", loginParams(buvid))
	if err != nil {
		return nil, fmt.Errorf("获取登录二维码失败：%w", err)
	}
	if !reply.is(0) {
		return nil, fmt.Errorf("获取登录二维码失败：%w", &apiError{reply.Code, reply.Message})
	}
	if reply.Data.URL == "" || reply.Data.AuthCode == "" {
		return nil, errors.New("获取登录二维码失败：响应缺少二维码或授权码")
	}
	authCode := reply.Data.AuthCode
	ctx, cancel := context.WithTimeoutCause(ctx, qrValidity, errQRExpired)
	defer cancel()
	onQR(reply.Data.URL)

	for {
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-time.After(qrPoll):
		}
		params := loginParams(buvid)
		params.Set("auth_code", authCode)
		reply, err := login(ctx, "/x/passport-tv-login/qrcode/poll", params)
		switch {
		case errors.Is(err, errNetwork):
			logger.Debugf("查询扫码结果失败，稍后再试：%v", err)
		case err != nil:
			return nil, err
		case reply.is(0):
			if reply.Data.TokenInfo.AccessToken == "" || reply.Data.MID == 0 {
				return nil, errors.New("登录响应缺少访问令牌或用户编号")
			}
			lifetime := cmp.Or(reply.Data.TokenInfo.ExpiresIn, int64(tokenLifetime/time.Second))
			return &Session{
				AccessToken: reply.Data.TokenInfo.AccessToken,
				MID:         reply.Data.MID,
				ExpiresAt:   new(time.Now().Unix() + lifetime),
			}, nil
		case reply.is(86038):
			return nil, errQRExpired
		default:
			logger.Debugf("等待扫码确认：%v", &apiError{reply.Code, reply.Message})
		}
	}
}
