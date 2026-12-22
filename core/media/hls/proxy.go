package hls

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"karamas/core/upstream"
)

// ErrExpired 资源不存在，或直播已滚动到之后的分片。
var ErrExpired = errors.New("HLS 资源已过期")

// Resource 播放器请求的一项内容，三种形式只有一种有值。
type Resource struct {
	// Playlist 重写后的清单。
	Playlist string
	// Data 已在内存中的媒体数据，MIME 说明其类型。
	Data []byte
	MIME string
	// URL 需要转发的上游地址，请求时使用 Referer。
	URL     *url.URL
	Referer string
}

// maxLiveEntries 直播保留的资源数。点播只登记一次，回拖时仍需访问开头，全部保留。
const maxLiveEntries = 1024

type entry struct {
	url      *url.URL
	playlist bool
}

// Proxy 重写 HLS 清单中的地址，清单、分片和密钥都经当前会话访问。
type Proxy struct {
	referer string
	// live 直播的根清单，每次请求都重新读取；点播时为 nil，使用已重写的 vod。
	live *url.URL
	vod  string

	mu sync.Mutex
	// entries 按编号连续排列，首项编号为 first。
	entries []entry
	first   uint64
	// ids 直播清单反复刷新，同一地址沿用原编号。
	ids map[string]uint64
}

// NewLiveProxy 确认 root 是 HLS 清单并创建直播代理。
func NewLiveProxy(ctx context.Context, root *url.URL, referer string) (*Proxy, error) {
	if _, _, err := FetchPlaylist(ctx, root, referer); err != nil {
		return nil, err
	}
	return &Proxy{referer: referer, live: root, first: 1, ids: make(map[string]uint64)}, nil
}

// NewVODProxy 创建点播代理。
func NewVODProxy(vod *VOD) (*Proxy, error) {
	p := &Proxy{referer: vod.Referer, first: 1}
	var err error
	p.vod, err = p.rewrite(vod.Text, vod.URL)
	return p, err
}

// Resource 返回清单引用的内容，资源不存在时返回 ErrExpired。
func (p *Proxy) Resource(ctx context.Context, name string) (*Resource, error) {
	target := p.live
	if name != "master.m3u8" {
		e, ok := p.lookup(name)
		if !ok {
			return nil, ErrExpired
		}
		if !e.playlist {
			return &Resource{URL: e.url, Referer: p.referer}, nil
		}
		target = e.url
	} else if target == nil {
		return &Resource{Playlist: p.vod}, nil
	}
	// 相对地址以重定向后的清单地址为基准，避免 CDN 重定向后目录解析错误。
	effective, text, err := FetchPlaylist(ctx, target, p.referer)
	if err != nil {
		return nil, err
	}
	text, err = p.rewrite(text, effective)
	return &Resource{Playlist: text}, err
}

func (p *Proxy) lookup(name string) (entry, bool) {
	name, ok := strings.CutPrefix(name, "resource-")
	number, _, dot := strings.Cut(name, ".")
	id, err := strconv.ParseUint(number, 10, 64)
	if !ok || !dot || err != nil {
		return entry{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if id < p.first || id-p.first >= uint64(len(p.entries)) {
		return entry{}, false
	}
	return p.entries[id-p.first], true
}

// FetchPlaylist 下载清单，返回的地址是重定向后的。
func FetchPlaylist(ctx context.Context, u *url.URL, referer string) (*url.URL, string, error) {
	effective, body, err := upstream.Fetch(ctx, u, referer, MaxPlaylistBytes)
	if err != nil {
		return nil, "", err
	}
	text, err := PlaylistText(body)
	return effective, text, err
}

// PlaylistText 去掉 BOM 并确认内容是 HLS 清单。
func PlaylistText(data []byte) (string, error) {
	data = upstream.TrimBOM(data)
	if !utf8.Valid(data) {
		return "", upstream.Invalid("HLS 清单不是 UTF-8")
	}
	if !bytes.HasPrefix(data, []byte("#EXTM3U")) {
		return "", upstream.Invalid("媒体源没有返回 HLS 清单")
	}
	return string(data), nil
}

func (p *Proxy) rewrite(text string, base *url.URL) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out strings.Builder
	variant := false
	add := func(value string, playlist bool) error {
		u, err := upstream.ResolveURL(base, value)
		if err != nil {
			return err
		}
		out.WriteString(p.register(u, playlist))
		return nil
	}
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line[0] != '#' {
			if err := add(line, variant); err != nil {
				return "", err
			}
			variant = false
			out.WriteByte('\n')
			continue
		}
		// RFC 8216 由标签决定地址的类型，子清单可以没有 .m3u8 扩展名。
		tag, _, _ := strings.Cut(line, ":")
		playlist := slices.Contains([]string{"#EXT-X-MEDIA", "#EXT-X-I-FRAME-STREAM-INF", "#EXT-X-RENDITION-REPORT"}, tag)
		variant = variant || tag == "#EXT-X-STREAM-INF"
		for {
			before, after, found := strings.Cut(line, `URI="`)
			out.WriteString(before)
			if !found {
				break
			}
			value, rest, closed := strings.Cut(after, `"`)
			if !closed {
				return "", upstream.Invalid("HLS 资源地址引号不完整")
			}
			out.WriteString(`URI="`)
			if err := add(value, playlist); err != nil {
				return "", err
			}
			out.WriteByte('"')
			line = rest
		}
		out.WriteByte('\n')
	}
	return out.String(), nil
}

// register 登记资源并返回代理地址，调用时持有 mu。
func (p *Proxy) register(u *url.URL, playlist bool) string {
	// 部分播放端按扩展名校验分片，代理地址须保留实际的媒体类型。
	extension := "bin"
	if playlist {
		extension = "m3u8"
	} else if ext := strings.ToLower(strings.TrimPrefix(path.Ext(u.EscapedPath()), ".")); slices.Contains([]string{"m3u8", "ts", "m4s", "mp4", "aac", "ac3", "ec3", "vtt", "webvtt", "key"}, ext) {
		extension = ext
	}
	key := fmt.Sprintf("%t %s", playlist, u)
	id, known := p.ids[key]
	if !known {
		id = p.first + uint64(len(p.entries))
		if p.live != nil {
			if len(p.entries) >= maxLiveEntries {
				oldest := p.entries[0]
				delete(p.ids, fmt.Sprintf("%t %s", oldest.playlist, oldest.url))
				p.entries = p.entries[1:]
				p.first++
			}
			p.ids[key] = id
		}
		p.entries = append(p.entries, entry{u, playlist})
	}
	return fmt.Sprintf("resource-%d.%s", id, extension)
}
