//go:build !android && !ios

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"runtime"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/netproxy"

	"karamas/core/upstream"
)

const (
	updateCheckTimeout    = 20 * time.Second
	updateDownloadTimeout = 15 * time.Minute
	maxManifestBytes      = 1 << 20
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
		data, err := readManifest(ctx, feed+name)
		if err == nil {
			s.mu.Lock()
			s.feed = feed
			s.mu.Unlock()
			return io.NopCloser(bytes.NewReader(data)), nil
		}
		logger.Warnf("检查更新源 %s 失败：%v", feed, err)
		last = err
	}
	return nil, last
}

// readManifest 每个更新源单独计时，前一个没有响应时仍能尝试下一个。
func readManifest(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()
	body, err := openURL(ctx, url)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return upstream.ReadBody(body, maxManifestBytes)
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

// canUpdate 开发版、未配置公钥的构建和用 deb 安装的应用不能自行更新。
func canUpdate() bool { return mygo.Updater.Enabled() }

func findUpdate(ctx context.Context) (*updateInfo, *pendingUpdate, error) {
	update, err := mygo.Updater.Check(ctx)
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
