// Package hls 生成和代理 HLS 清单：DASH 分轨转 HLS、点播清单选档、直播清单重写。
package hls

import (
	"context"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"karamas/core/upstream"
)

// Track 生成 HLS 清单所需的一条 DASH 分轨。
type Track struct {
	// URLs 主地址在前，其余为备用 CDN。
	URLs      []string
	Codecs    string
	Bandwidth int64
	Init      upstream.Range
	Index     upstream.Range
	// Refresh 地址全部失效后重新取源，返回的必须是同一条轨道；nil 表示不支持。
	Refresh func(context.Context) (*Track, error)
}

// Tracks 一首歌的视频轨和音频轨。
type Tracks struct{ Video, Audio *Track }

const maxIndexBytes = 1 << 20

var codecsPattern = regexp.MustCompile(`^[0-9A-Za-z.,-]+$`)

// NewTrack 校验取源接口给出的分轨信息，init 和 index 形如 "0-815"（两端都包含）。信息不完整时 ok 为 false。
func NewTrack(rawURL, codecs string, bandwidth int64, init, index string) (track *Track, ok bool) {
	parse := func(value string) (upstream.Range, bool) {
		a, b, ok := strings.Cut(value, "-")
		start, err1 := strconv.ParseInt(a, 10, 64)
		end, err2 := strconv.ParseInt(b, 10, 64)
		r := upstream.Range{Start: start, End: end + 1}
		return r, ok && err1 == nil && err2 == nil && start >= 0 && r.Len() > 0 && r.Len() <= maxIndexBytes
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || strings.ContainsAny(rawURL, "\r\n\"") || !codecsPattern.MatchString(codecs) {
		return nil, false
	}
	initRange, ok1 := parse(init)
	indexRange, ok2 := parse(index)
	if !ok1 || !ok2 {
		return nil, false
	}
	return &Track{URLs: []string{rawURL}, Codecs: codecs, Bandwidth: bandwidth, Init: initRange, Index: indexRange}, true
}
