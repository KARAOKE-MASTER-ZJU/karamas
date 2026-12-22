package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/egoist/mygo"
	"golang.org/x/mod/semver"

	"karamas/app/src-mygo/android"
	"karamas/core/config"
	"karamas/core/upstream"
)

const (
	updateCheckTimeout    = 20 * time.Second
	updateDownloadTimeout = 15 * time.Minute
	maxManifestBytes      = 1 << 20
)

// updateFeeds 依次尝试的更新源，国内网络优先使用 CNB。
var updateFeeds = []string{
	"https://cnb.cool/KARAOKE-MASTER-ZJU/karamas/-/releases/latest/download/android-update.json",
	"https://github.com/KARAOKE-MASTER-ZJU/karamas/releases/latest/download/android-update.json",
}

var updateClient = &http.Client{Transport: upstream.NewTransport(updateCheckTimeout, 30*time.Second)}

// androidManifest 更新清单，格式与已发布版本使用的一致。
type androidManifest struct {
	Version     string                     `json:"version"`
	VersionCode int64                      `json:"versionCode"`
	Notes       string                     `json:"notes"`
	Platforms   map[string]androidArtifact `json:"platforms"`
}

type androidArtifact struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type pendingUpdate struct {
	artifact    androidArtifact
	versionCode int64
	path        string
	downloaded  bool
}

// androidABI 更新清单里当前设备使用的安装包。
var androidABI = map[string]string{"arm64": "arm64-v8a", "arm": "armeabi-v7a", "386": "x86", "amd64": "x86_64"}[runtime.GOARCH]

// canUpdate APK 由系统安装，所有构建都支持。
func canUpdate() bool { return true }

func findUpdate(ctx context.Context) (*updateInfo, *pendingUpdate, error) {
	installed, err := android.VersionCode(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, feed := range updateFeeds {
		var info *updateInfo
		var pending *pendingUpdate
		if info, pending, err = checkFeed(ctx, feed, installed); err == nil {
			return info, pending, nil
		}
		logger.Warnf("检查更新源 %s 失败：%v", feed, err)
	}
	return nil, nil, err
}

func checkFeed(ctx context.Context, feed string, installed int64) (*updateInfo, *pendingUpdate, error) {
	// 每个更新源单独计时，前一个没有响应时仍能尝试下一个。
	ctx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()
	response, err := getUpdate(ctx, feed)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	data, err := upstream.ReadBody(response.Body, maxManifestBytes)
	if err != nil {
		return nil, nil, err
	}
	var manifest androidManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, nil, err
	}
	// beta 与正式版可能共用 versionCode，由版本号判断是否有新版。
	if semver.Compare("v"+manifest.Version, "v"+mygo.App.Version()) <= 0 || manifest.VersionCode < installed {
		return nil, nil, nil
	}
	artifact, ok := manifest.Platforms[androidABI]
	if !ok {
		return nil, nil, errors.New("此版本没有适合当前设备的安装包")
	}
	if u, err := url.Parse(artifact.URL); err != nil || u.Scheme != "https" {
		return nil, nil, errors.New("更新地址必须使用 HTTPS")
	}
	if artifact.Size <= 0 || len(artifact.SHA256) != sha256.Size*2 {
		return nil, nil, errors.New("更新信息不完整，请稍后重试")
	}
	return &updateInfo{manifest.Version, manifest.Notes}, &pendingUpdate{artifact: artifact, versionCode: manifest.VersionCode}, nil
}

func getUpdate(ctx context.Context, address string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "karamas/"+config.Version)
	response, err := updateClient.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, &upstream.StatusError{Action: "下载失败", Code: response.StatusCode}
	}
	return response, nil
}

// download 下载安装包并校验大小和 SHA-256。
func (p *pendingUpdate) download(ctx context.Context, cache string, progress func(downloaded, total int64)) error {
	if p.downloaded {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, updateDownloadTimeout)
	defer cancel()
	directory := filepath.Join(cache, "updates")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	partial := filepath.Join(directory, "pending.apk.part")
	defer os.Remove(partial)
	response, err := getUpdate(ctx, p.artifact.URL)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	file, err := os.Create(partial)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	report := &progressWriter{total: p.artifact.Size, report: progress}
	// 多读一个字节，用来发现比清单更大的文件。
	size, err := io.Copy(io.MultiWriter(file, hash, report), io.LimitReader(response.Body, p.artifact.Size+1))
	if err != nil {
		return err
	}
	if size != p.artifact.Size || hex.EncodeToString(hash.Sum(nil)) != p.artifact.SHA256 {
		return errors.New("安装包下载不完整，请重新下载")
	}
	if err := file.Close(); err != nil {
		return err
	}
	path := filepath.Join(directory, "pending.apk")
	if err := os.Rename(partial, path); err != nil {
		return err
	}
	p.path, p.downloaded = path, true
	return nil
}

type progressWriter struct {
	done, total int64
	report      func(downloaded, total int64)
}

func (w *progressWriter) Write(data []byte) (int, error) {
	w.done += int64(len(data))
	w.report(w.done, w.total)
	return len(data), nil
}

func (p *pendingUpdate) install(ctx context.Context) error {
	return android.InstallUpdate(ctx, p.path, p.versionCode)
}
