//go:build !android && !ios

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"runtime"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/netproxy"
)

const (
	updateCheckTimeout    = 20 * time.Second
	updateDownloadTimeout = 15 * time.Minute
)

// updateFeeds 依次尝试的更新源，国内网络优先使用 CNB。
var updateFeeds = []string{
	"https://cnb.cool/KARAOKE-MASTER-ZJU/karamas/-/releases/latest/download/",
	"https://github.com/KARAOKE-MASTER-ZJU/karamas/releases/latest/download/",
}

func init() { mygo.Updater.SetSource(new(feedSource)) }

// feedSource 从第一个可用的更新源读取清单，安装包也从同一来源下载；签名由 MyGO 校验。
type feedSource struct {
	mu   sync.Mutex
	feed string
}

func (s *feedSource) Manifest(ctx context.Context, _ bool) (io.ReadCloser, error) {
	name := fmt.Sprintf("update-%s-%s.json", runtime.GOOS, runtime.GOARCH)
	var last error
	for _, feed := range updateFeeds {
		// 只限制建立响应的时间，清单正文很小，由调用方的 ctx 约束。
		body, err := openURL(ctx, feed+name)
		if err == nil {
			s.mu.Lock()
			s.feed = feed
			s.mu.Unlock()
			return body, nil
		}
		logger.Warnf("检查更新源 %s 失败：%v", feed, err)
		last = err
	}
	return nil, last
}

func (s *feedSource) Open(ctx context.Context, url string) (io.ReadCloser, error) {
	s.mu.Lock()
	feed := s.feed
	s.mu.Unlock()
	body, err := openURL(ctx, feed+path.Base(url))
	if err != nil && ctx.Err() == nil {
		return openURL(ctx, url)
	}
	return body, err
}

func openURL(ctx context.Context, url string) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	response, err := (&http.Client{Transport: netproxy.Transport()}).Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("HTTP %s", response.Status)
	}
	return response.Body, nil
}

type pendingUpdate struct {
	update     *mygo.Update
	downloaded bool
}

func findUpdate(ctx context.Context) (*updateInfo, *pendingUpdate, error) {
	ctx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()
	update, err := mygo.Updater.Check(ctx)
	if errors.Is(err, mygo.ErrUpdatesDisabled) {
		return nil, nil, errors.New("当前构建未配置应用更新，请使用正式发布版")
	}
	if err != nil || update == nil {
		return nil, nil, err
	}
	return &updateInfo{update.Version, update.Notes}, &pendingUpdate{update: update}, nil
}

// download 下载、校验并替换应用文件；正在运行的版本不受影响，重启后才切到新版。
func (p *pendingUpdate) download(ctx context.Context, _ string, progress func(downloaded, total int64)) error {
	if p.downloaded {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, updateDownloadTimeout)
	defer cancel()
	if err := p.update.Install(ctx, progress); err != nil {
		return err
	}
	p.downloaded = true
	return nil
}

func (p *pendingUpdate) install(context.Context) error {
	mygo.App.Relaunch()
	return nil
}
