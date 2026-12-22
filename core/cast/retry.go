package cast

import (
	"context"
	"time"

	"karamas/core/log"
	"karamas/core/upstream"
)

const (
	requestAttempts = 3
	retryInterval   = time.Second
)

var logger = log.New("CAST")

// RetryRequest 发送设备控制请求，只在超时时重发。send 应在收到响应头后返回，
// 媒体准备和响应体读取不放在里面。
func RetryRequest[T any](ctx context.Context, what string, send func(context.Context) (T, error)) (T, error) {
	for attempt := 1; ; attempt++ {
		value, err := send(ctx)
		if err == nil || attempt == requestAttempts || ctx.Err() != nil || !upstream.IsTimeout(err) {
			return value, err
		}
		logger.Warnf("%s：请求超时，1 秒后重发（%d/%d），错误=%v", what, attempt, requestAttempts-1, err)
		select {
		case <-ctx.Done():
			return value, context.Cause(ctx)
		case <-time.After(retryInterval):
		}
	}
}
