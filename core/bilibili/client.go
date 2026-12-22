package bilibili

import (
	"cmp"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"karamas/core/config"
	"karamas/core/log"
	"karamas/core/upstream"
)

const (
	// APIHost B 站接口地址。
	APIHost = "https://api.bilibili.com"
	// AppKey 云视听小电视的应用标识，登录、签名取源和投屏共用。
	AppKey    = "4409e2ce8ffd12b8"
	appSecret = "59b43e04ad6965f34319062b478f83dd"

	webUserAgent = "Mozilla/5.0"
	tvUserAgent  = "Mozilla/5.0 BiliTV/1.8.5 os/android model/OPD2404 mobi_app/android_tv_yst build/108500 channel/dangbei innerVer/108500 osVer/16 network/2"

	referer         = "https://www.bilibili.com/"
	maxResponseSize = 8 << 20
)

var (
	logger = log.New("BILIBILI")
	// 取源日志与 DLNA 起播日志使用同一目标，便于对照。
	mediaLogger = log.New("DLNA1080")
)

// Client 访问 B 站接口使用的客户端。
var Client = &http.Client{
	Transport: upstream.HTTP1Only(upstream.NewTransport(config.APITimeout, config.APIIdleTimeout)),
	Timeout:   config.APITimeout,
}

// Encode 编码请求参数，空格写作 %20；签名和表单使用同一种写法。
func Encode(params url.Values) string { return strings.ReplaceAll(params.Encode(), "+", "%20") }

// sign 编码并签名请求参数。
func sign(params url.Values) string {
	query := Encode(params)
	digest := md5.Sum([]byte(query + appSecret))
	return query + "&sign=" + hex.EncodeToString(digest[:])
}

func timestamp() string { return strconv.FormatInt(time.Now().Unix(), 10) }

// NewTVRequest 创建以小电视客户端身份发出的请求；form 非空时用 POST 提交。
func NewTVRequest(ctx context.Context, endpoint, form string) (*http.Request, error) {
	method := http.MethodGet
	if form != "" {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(form))
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", tvUserAgent)
	if form != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return req, nil
}

// apiError 接口返回的业务错误。
type apiError struct {
	code    *int64
	message string
}

func (e *apiError) Error() string {
	code := "null"
	if e.code != nil {
		code = strconv.FormatInt(*e.code, 10)
	}
	return fmt.Sprintf("%s (%s)", cmp.Or(e.message, "B站接口返回错误"), code)
}

// get 请求网页接口并解析 data 字段。签名参数在地址里，返回的错误不带地址。
func get(ctx context.Context, path, query, referer string, data any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, APIHost+path+"?"+query, nil)
	if err != nil {
		return upstream.StripURL(err)
	}
	req.Header.Set("User-Agent", webUserAgent)
	req.Header.Set("Referer", referer)
	resp, err := Client.Do(req)
	if err != nil {
		return upstream.StripURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return &upstream.StatusError{Action: "请求被拒绝", Code: resp.StatusCode}
	}
	body, err := upstream.ReadBody(resp.Body, maxResponseSize)
	if err != nil {
		return fmt.Errorf("读取响应失败：%w", err)
	}
	var reply struct {
		Code    *int64          `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		return fmt.Errorf("解析响应失败：%w", err)
	}
	if reply.Code == nil || *reply.Code != 0 {
		return &apiError{reply.Code, reply.Message}
	}
	if len(reply.Data) == 0 {
		return nil
	}
	if err := json.Unmarshal(reply.Data, data); err != nil {
		return fmt.Errorf("解析响应失败：%w", err)
	}
	return nil
}
