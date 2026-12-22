package bilibili

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Video 一个普通 BV 视频的分 P，Page 从 0 开始。
type Video struct {
	BVID string
	Page int
}

var errNotVideo = errors.New("仅支持普通 BV 视频")

// ParseVideo 解析 BV 号、网页地址、bilibili://video/ 地址和带分 P 的内部格式（BVxxx-page0）。
func ParseVideo(input string) (Video, error) {
	v := Video{BVID: input}
	var err error
	if strings.HasPrefix(input, "bilibili://") || strings.HasPrefix(input, "https://") || strings.HasPrefix(input, "http://") {
		v, err = parseVideoURL(input)
	} else if bvid, page, ok := strings.Cut(input, "-page"); ok {
		v.BVID = bvid
		v.Page, err = parsePageIndex(page)
	}
	if err != nil {
		return Video{}, err
	}
	if !validBVID(v.BVID) {
		return Video{}, errNotVideo
	}
	return v, nil
}

func parseVideoURL(input string) (Video, error) {
	u, err := url.Parse(input)
	if err != nil {
		return Video{}, errors.New("无效的视频 URL")
	}
	path := strings.Trim(u.EscapedPath(), "/")
	query := u.Query()
	if u.Scheme == "bilibili" {
		if u.Hostname() != "video" {
			return Video{}, errNotVideo
		}
		// 点歌台的地址用从 0 开始的 page，优先于网页使用的 p。
		if query.Has("page") {
			page, err := parsePageIndex(query.Get("page"))
			return Video{path, page}, err
		}
	} else {
		switch strings.ToLower(u.Hostname()) {
		case "www.bilibili.com", "bilibili.com", "m.bilibili.com":
		default:
			return Video{}, errNotVideo
		}
		var ok bool
		if path, ok = strings.CutPrefix(path, "video/"); !ok {
			return Video{}, errNotVideo
		}
	}
	if !query.Has("p") {
		return Video{BVID: path}, nil
	}
	number, err := parsePageIndex(query.Get("p"))
	if err != nil || number == 0 {
		return Video{}, errors.New("无效的分 P 页码")
	}
	return Video{path, number - 1}, nil
}

func parsePageIndex(value string) (int, error) {
	page, err := strconv.ParseUint(value, 10, 31)
	if err != nil {
		return 0, errors.New("无效的分 P 索引")
	}
	return int(page), nil
}

func validBVID(s string) bool {
	if len(s) != 12 || !strings.HasPrefix(s, "BV") {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

// String 返回播放状态和歌曲比较统一使用的内部格式 BVxxx-page0。
func (v Video) String() string { return fmt.Sprintf("%s-page%d", v.BVID, v.Page) }

// AID 换算 BV 号对应的 AV 号。
// 算法见 https://socialsisteryi.github.io/bilibili-API-collect/docs/misc/bvid_desc.html
func (v Video) AID() uint64 {
	const (
		alphabet = "FcwAPNKTMug3GV5Lj7EJnHpWsx4tb8haYeviqBz6rkCy12mUSDQX9RdoZf"
		mask     = 1<<51 - 1
		xor      = 23442827791579
	)
	digits := v.BVID[3:]
	var n uint64
	for _, i := range [...]int{6, 4, 2, 3, 1, 5, 0, 7, 8} {
		n = n*uint64(len(alphabet)) + uint64(max(strings.IndexByte(alphabet, digits[i]), 0))
	}
	return n&mask ^ xor
}

// Part 公开的分 P 信息，PageIndex 从 0 开始，Page 用于展示。
type Part struct {
	PageIndex int    `json:"pageIndex"`
	Page      int    `json:"page"`
	CID       uint64 `json:"cid"`
	Part      string `json:"part"`
	Duration  int    `json:"durationSecs"`
}

// Parts 获取视频的全部分 P。
func Parts(ctx context.Context, bvid string) ([]Part, error) {
	var items []struct {
		Page     int    `json:"page"`
		CID      uint64 `json:"cid"`
		Part     string `json:"part"`
		Duration *int   `json:"duration"`
	}
	if err := get(ctx, "/x/player/pagelist", url.Values{"bvid": {bvid}}.Encode(), referer, &items); err != nil {
		if e, ok := errors.AsType[*apiError](err); ok {
			return nil, fmt.Errorf("B站 API 错误: %w", e)
		}
		return nil, fmt.Errorf("获取分 P 信息失败：%w", err)
	}
	if len(items) == 0 {
		return nil, errors.New("该视频没有可用的分 P 数据")
	}
	parts := make([]Part, len(items))
	for i, item := range items {
		switch {
		case item.Page != i+1:
			return nil, errors.New("无效的分 P 页码")
		case item.CID == 0:
			return nil, errors.New("无效的 CID")
		case item.Duration == nil || *item.Duration < 0:
			return nil, errors.New("无效的分 P 时长")
		}
		name := item.Part
		if name == "" {
			name = fmt.Sprintf("P%d", item.Page)
		}
		parts[i] = Part{PageIndex: i, Page: item.Page, CID: item.CID, Part: name, Duration: *item.Duration}
	}
	return parts, nil
}

// Part 获取这个分 P 的 CID 和时长。
func (v Video) Part(ctx context.Context) (Part, error) {
	parts, err := Parts(ctx, v.BVID)
	if err != nil {
		return Part{}, err
	}
	if v.Page >= len(parts) {
		return Part{}, fmt.Errorf("分 P 超出范围: %d", v.Page)
	}
	return parts[v.Page], nil
}

// Cover 返回视频封面的 HTTPS 地址。
func Cover(ctx context.Context, song string) (string, error) {
	video, err := ParseVideo(song)
	if err != nil {
		return "", err
	}
	var info struct {
		Pic string `json:"pic"`
	}
	if err := get(ctx, "/x/web-interface/view", url.Values{"bvid": {video.BVID}}.Encode(), referer, &info); err != nil {
		return "", fmt.Errorf("获取封面失败：%w", err)
	}
	if strings.TrimSpace(info.Pic) == "" {
		return "", errors.New("B站未返回封面地址")
	}
	u, err := url.Parse(info.Pic)
	if err != nil || u.Host == "" {
		return "", errors.New("无效的封面地址")
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "https"
	case "https":
	default:
		return "", errors.New("不支持的封面地址协议")
	}
	return u.String(), nil
}
