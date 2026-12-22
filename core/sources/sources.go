// Package sources 识别歌曲地址并取得可播放的媒体源。
package sources

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"karamas/core/bilibili"
	"karamas/core/media/hls"
	"karamas/core/model"
)

// Qualities 查询可提供的档位，只读取页面、播放元数据和 HLS 清单，不下载媒体。
func Qualities(ctx context.Context, song string) ([]model.MediaQuality, error) {
	if _, err := bilibili.ParseVideo(song); err == nil {
		return bilibili.MediaQualities(ctx, song)
	}
	if IsYouTube(song) {
		formats := []model.Format{model.DASH, model.HLS}
		return []model.MediaQuality{
			{QN: uint32(model.P720), Label: model.P720.Label(), Formats: formats},
			{QN: uint32(model.P1080), Label: model.P1080.Label(), Formats: formats},
		}, nil
	}
	video, err := ParseAcFun(song)
	if err != nil {
		return nil, err
	}
	var items []model.MediaQuality
	if video != nil {
		items, err = video.qualities(ctx)
	} else {
		items, err = httpQualities(ctx, song)
	}
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(items, func(a, b model.MediaQuality) int { return cmp.Compare(a.QN, b.QN) })
	return slices.CompactFunc(items, func(a, b model.MediaQuality) bool { return a.QN == b.QN }), nil
}

// vodQuality 点播清单的一档；joinable 表示分片可以直接拼接成一个 TS。
func vodQuality(q model.Quality, label string, joinable bool) model.MediaQuality {
	formats := []model.Format{model.HLS}
	if joinable {
		formats = []model.Format{model.TS, model.HLS}
	}
	return model.MediaQuality{QN: uint32(q), Label: label, Formats: formats}
}

// SupportsSplitTracks 报告是否为音视频分轨的站点；这类源在设备直连时仍可由本机生成 HLS 清单。
func SupportsSplitTracks(song string) bool {
	_, err := bilibili.ParseVideo(song)
	return err == nil || IsYouTube(song)
}

// DirectMedia 设备直连时使用的地址。
type DirectMedia struct {
	URL    string
	Choice model.Choice
	// Duration 未知时为 0。
	Duration int
	Live     bool
}

func directVOD(vod *hls.VOD) *DirectMedia {
	return &DirectMedia{
		URL:      vod.URL.String(),
		Choice:   model.Choice{Quality: vod.Quality, Format: model.HLS},
		Duration: vod.Seconds(),
	}
}

// ErrLivePage 歌曲是直播网页，设备不能直接读取，要由本机解析并转发。
var ErrLivePage = errors.New("直播网页需要经本机转发")

// ResolveDirect 取得设备可以自行读取的地址，覆盖通用链接、A 站、B 站和 YouTube。
// mode 不允许可用格式时返回带设置提示的错误，直播网页返回 ErrLivePage。
func ResolveDirect(ctx context.Context, song string, preferred model.Choice, mode model.Mode) (*DirectMedia, error) {
	unavailable := &model.UnavailableError{Mode: mode}
	allowsHLS := slices.Contains(mode.Formats(), model.HLS)
	if IsYouTube(song) {
		return nil, unavailable
	}
	if acfun, err := ParseAcFun(song); err != nil {
		return nil, err
	} else if acfun != nil {
		if !allowsHLS {
			return nil, unavailable
		}
		vod, err := acfun.Resolve(ctx, preferred.Quality)
		if err != nil {
			return nil, err
		}
		return directVOD(vod), nil
	}
	video, err := bilibili.ParseVideo(song)
	if err == nil {
		media, err := bilibili.ResolveMedia(ctx, video, preferred, []model.Format{model.MP4})
		if err != nil {
			return nil, err
		}
		return &DirectMedia{URL: media.URL, Choice: media.Choice}, nil
	}
	if !strings.HasPrefix(song, "http://") && !strings.HasPrefix(song, "https://") {
		return nil, err
	}

	// 地址已写明格式时不发起请求，签名参数原样交给设备。
	original := &DirectMedia{URL: song, Choice: model.Choice{Quality: model.Original, Format: model.MP4}}
	switch originalFormat(song) {
	case model.MP4:
		return original, nil
	case model.TS:
		return nil, errors.New("单个 TS 文件需要使用 DLNA 媒体反向代理")
	}
	media, err := ResolveHTTP(ctx, song, preferred.Quality)
	switch {
	case err != nil:
		return nil, fmt.Errorf("识别媒体失败：%w", err)
	case media.LivePage:
		return nil, ErrLivePage
	case media.VOD != nil && !allowsHLS:
		return nil, unavailable
	case media.VOD != nil:
		return directVOD(media.VOD), nil
	case media.Live != nil:
		return &DirectMedia{URL: song, Choice: model.Choice{Quality: preferred.Quality, Format: model.HLS}, Live: true}, nil
	default:
		return original, nil
	}
}
