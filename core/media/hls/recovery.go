package hls

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"

	"karamas/core/config"
	"karamas/core/upstream"
)

var (
	errNoURL           = errors.New("HLS 没有可用的媒体地址")
	errRecoveryTimeout = errors.New("HLS 媒体恢复超时，请重新播放")
	errCDNTimeout      = errors.New("HLS CDN 请求超时")
)

const (
	urlAttempts   = 2
	retryInterval = 200 * time.Millisecond
)

// loadFunc 从指定地址读取，refreshed 表示地址来自重新取源。
type loadFunc func(ctx context.Context, url string, refreshed bool) error

// recover 依次尝试各地址，全部失败后重新取源一次。成功后 t 保留可用的地址，失败时不变。
func (t *Track) recover(ctx context.Context, budget time.Duration, load loadFunc) error {
	ctx, cancel := context.WithTimeoutCause(ctx, budget, errRecoveryTimeout)
	defer cancel()
	// 为重新取源保留时间，避免失效的 CDN 耗尽整个恢复窗口。
	share := (budget - config.APITimeout) / 2
	candidate := *t
	err := candidate.tryURLs(ctx, share, false, load)
	if err != nil && t.Refresh != nil && ctx.Err() == nil {
		var fresh *Track
		if fresh, err = t.Refresh(ctx); err == nil {
			logger.Infof("HLS 已重新取源，尝试恢复下载")
			// 播放器已经拿到清单，重新取源不能切换编码或轨道布局。
			if fresh.Codecs != t.Codecs || fresh.Bandwidth != t.Bandwidth || fresh.Init != t.Init || fresh.Index != t.Index {
				return upstream.Invalid("重新取源后的 HLS 轨道已变化，请重新播放")
			}
			candidate = *fresh
			candidate.Refresh = t.Refresh
			err = candidate.tryURLs(ctx, share, true, load)
		}
	}
	if ctx.Err() != nil && err != nil {
		return context.Cause(ctx)
	}
	if err != nil {
		return fmt.Errorf("HLS 媒体恢复失败：%w", err)
	}
	*t = candidate
	return nil
}

func (t *Track) tryURLs(ctx context.Context, budget time.Duration, refreshed bool, load loadFunc) error {
	ctx, cancel := context.WithTimeoutCause(ctx, budget, errCDNTimeout)
	defer cancel()
	last := errNoURL
	for i, u := range t.URLs {
		for attempt := range urlAttempts {
			if attempt > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(retryInterval):
				}
			}
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			err := load(ctx, u, refreshed)
			if err == nil {
				t.URLs = slices.Concat(t.URLs[i:], t.URLs[:i])
				return nil
			}
			logger.Warnf("HLS 请求失败：endpoint=%s, attempt=%d, refreshed=%t, error=%v", endpoint(u), attempt+1, refreshed, err)
			if last = err; !retryable(err) {
				break
			}
		}
	}
	return last
}

// retryable 报告同一地址是否值得重试：内容不符或地址被拒绝时直接换下一个。
func retryable(err error) bool {
	if status, ok := errors.AsType[*upstream.StatusError](err); ok {
		return status.Code >= 500
	}
	return !errors.Is(err, upstream.ErrInvalid)
}

// endpoint 只保留来源，避免签名参数进入日志。
func endpoint(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}
