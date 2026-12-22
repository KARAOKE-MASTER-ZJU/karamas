package sources

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"karamas/core/media/live"
	"karamas/core/upstream"
)

// 明确标明格式的媒体直链，不需要当作网页探测。
var mediaExtensions = []string{
	".mp4", ".m4v", ".mkv", ".webm", ".mov", ".flv", ".mp3", ".m4a", ".aac", ".ogg", ".wav", ".m3u8", ".mpd", ".ts", ".m4s",
}

// ResolveLive 识别直播网页；不是直播页时返回 nil。明确标明格式的媒体直链不会发起请求。
func ResolveLive(ctx context.Context, song string) (*live.Source, error) {
	page, err := url.Parse(song)
	if err != nil || page.Scheme != "http" && page.Scheme != "https" || SupportsSplitTracks(song) {
		return nil, nil
	}
	if video, err := parseAcFun(song); video != nil || err != nil {
		return nil, err
	}
	if slices.Contains(mediaExtensions, strings.ToLower(path.Ext(page.EscapedPath()))) {
		return nil, nil
	}
	resp, contentType, err := open(ctx, page, "Mozilla/5.0")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if !isHTML(contentType) {
		return nil, nil
	}
	if resp.StatusCode/100 != 2 {
		return nil, &upstream.StatusError{Action: "读取直播页面失败", Code: resp.StatusCode}
	}
	body, err := upstream.ReadBody(resp.Body, maxPageBytes)
	if err != nil {
		return nil, err
	}
	return parseLivePage(resp.Request.URL, body)
}

// parseLivePage 从页面的播放配置取得直播源。相对地址以重定向后的页面为基准，支持换域名和房间路径。
func parseLivePage(page *url.URL, body []byte) (*live.Source, error) {
	if !utf8.Valid(body) {
		return nil, upstream.Invalid("直播页面不是 UTF-8")
	}
	config := pageConfig(string(body))
	if config == nil {
		return nil, upstream.Invalid("网页没有支持的直播播放配置")
	}
	source, err := liveSource(page, config)
	if err != nil {
		return nil, err
	}
	source.Referer = upstream.Origin(page)
	return source, nil
}

func liveSource(page *url.URL, config map[string]any) (*live.Source, error) {
	if urls, ok := config["urls"]; ok {
		if config["isLive"] != true {
			return nil, upstream.Invalid("当前页面没有提供直播")
		}
		address, err := bestAddress(urls)
		if err != nil {
			return nil, err
		}
		u, err := upstream.ResolveURL(page, address)
		if err != nil {
			return nil, err
		}
		return &live.Source{Manifest: u}, nil
	}

	kind := config["sourceType"]
	if kind != "dash" && kind != "hls" {
		return nil, upstream.Invalid("不支持此房间的直播源类型")
	}
	slug, _ := config["slug"].(string)
	if slug == "" {
		return nil, upstream.Invalid("播放配置缺少房间标识，无法确定媒体入口")
	}
	// 页面播放器通过 /room/{slug}/index.mpd 或 index.m3u8 访问媒体。
	entry := func(name string) *url.URL {
		return &url.URL{
			Scheme: page.Scheme, Host: page.Host,
			Path: "/room/" + slug + "/" + name, RawPath: "/room/" + url.PathEscape(slug) + "/" + name,
		}
	}
	if kind == "hls" {
		// 页面播放器在非空 keyUrl 时启用自定义 HLS 解密；当前未接入这套扩展。
		if keyURL, _ := config["keyUrl"].(string); keyURL != "" {
			return nil, upstream.Invalid("当前不支持页面播放器的自定义 HLS 解密")
		}
		return &live.Source{Manifest: entry("index.m3u8")}, nil
	}
	source := &live.Source{Manifest: entry("index.mpd"), DASH: true, Keys: map[live.Key]live.Key{}}
	keys, _ := config["keys"].(map[string]any)
	for id, value := range keys {
		text, _ := value.(string)
		kid, err1 := parseKey(id)
		key, err2 := parseKey(text)
		if err1 != nil || err2 != nil {
			return nil, upstream.Invalid("直播密钥格式无效")
		}
		source.Keys[kid] = key
	}
	return source, nil
}

// bestAddress 取得媒体地址；urls 是按画质列出的表时选最高的一档。
func bestAddress(urls any) (string, error) {
	if address, ok := urls.(string); ok {
		return address, nil
	}
	variants, ok := urls.(map[string]any)
	if !ok {
		return "", upstream.Invalid("页面媒体地址格式不支持")
	}
	best, height := "", 0
	for _, label := range slices.Sorted(maps.Keys(variants)) {
		h, err := strconv.Atoi(strings.TrimRight(label, "pP"))
		if err != nil || h <= 0 {
			return "", upstream.Invalid("播放配置含有不支持的画质标签")
		}
		address, ok := variants[label].(string)
		if !ok {
			return "", upstream.Invalid("画质表中的媒体地址不是字符串")
		}
		if h > height {
			best, height = address, h
		}
	}
	if height == 0 {
		return "", upstream.Invalid("页面没有可用的媒体地址")
	}
	return best, nil
}

// pageConfig 从 Next.js 的 RSC 数据中找出播放配置，没有时返回 nil。
func pageConfig(html string) map[string]any {
	var payload strings.Builder
	_, rest, _ := strings.Cut(html, "self.__next_f.push(")
	for part := range strings.SplitSeq(rest, "self.__next_f.push(") {
		// 从 JSON 本身确定字符串边界，避免依赖 Next.js 的 chunk 名称和模块编号。
		var chunk []any
		if json.NewDecoder(strings.NewReader(part)).Decode(&chunk) == nil && len(chunk) > 1 && chunk[0] == 1.0 {
			text, _ := chunk[1].(string)
			payload.WriteString(text)
		}
	}
	// RSC 的每行是 id:JSON 记录；只解析 JSON 内容，跳过模块引用等其他记录。
	for line := range strings.Lines(payload.String()) {
		_, record, _ := strings.Cut(line, ":")
		var value any
		if json.Unmarshal([]byte(record), &value) == nil {
			if config := findConfig(value); config != nil {
				return config
			}
		}
	}
	return nil
}

func findConfig(value any) map[string]any {
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			if config := findConfig(item); config != nil {
				return config
			}
		}
	case map[string]any:
		_, urls := value["urls"]
		_, sourceType := value["sourceType"]
		if urls || sourceType {
			return value
		}
		// 固定遍历顺序，同一页面每次选中同一份配置。
		for _, key := range slices.Sorted(maps.Keys(value)) {
			if config := findConfig(value[key]); config != nil {
				return config
			}
		}
	}
	return nil
}

func parseKey(text string) (key live.Key, err error) {
	data, err := hex.DecodeString(strings.ReplaceAll(text, "-", ""))
	if err != nil || len(data) != len(key) {
		return key, fmt.Errorf("密钥长度应为 %d 字节", len(key))
	}
	copy(key[:], data)
	return key, nil
}
