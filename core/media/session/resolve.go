package session

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"karamas/core/bilibili"
	"karamas/core/media/hls"
	"karamas/core/media/live"
	"karamas/core/media/mp4"
	"karamas/core/media/virtualfile"
	"karamas/core/model"
	"karamas/core/sources"
	"karamas/core/upstream"
)

// prepareTimeout 只下载索引和元数据，超过这个时间说明上游不可用。
const prepareTimeout = time.Minute

// resolve 识别歌曲来源，选择可用的清晰度和取源方式并准备媒体。
func (s *Session) resolve(ctx context.Context) (Media, error) {
	if video, err := sources.ParseAcFun(s.Song); err != nil {
		return nil, err
	} else if video != nil {
		vod, err := video.Resolve(ctx, s.Preferred.Quality)
		if err != nil {
			return nil, err
		}
		return s.prepareVOD(ctx, vod)
	}
	if sources.IsYouTube(s.Song) {
		return s.resolveYouTube(ctx)
	}
	video, err := bilibili.ParseVideo(s.Song)
	if err == nil {
		return s.resolveBilibili(ctx, video)
	}
	if !strings.HasPrefix(s.Song, "http://") && !strings.HasPrefix(s.Song, "https://") {
		return nil, err
	}
	return s.resolveHTTP(ctx)
}

func (s *Session) resolveHTTP(ctx context.Context) (Media, error) {
	source, err := sources.ResolveHTTP(ctx, s.Song, s.Preferred.Quality)
	if err != nil {
		return nil, err
	}
	if source.VOD != nil {
		return s.prepareVOD(ctx, source.VOD)
	}
	if source.Live != nil {
		media, err := live.Prepare(ctx, source.Live, s.Preferred.Quality, s.audioDelay)
		if err != nil {
			return nil, err
		}
		s.setChoice(media.Quality, model.HLS)
		return &stream{source: media, live: true, adjustable: media.AudioDelay}, nil
	}
	// 与识别链接时一致，网站可能只接受自己的来源页。
	url, referer := source.URL.String(), upstream.Origin(source.URL)
	var media Media
	format := model.MP4
	switch source.Container {
	case sources.FLV:
		media = &direct{Remote: Remote{URL: url, Referer: referer}, player: PlayerFLV, size: source.Size}
	case sources.TS:
		if !s.allows(model.TS) {
			return nil, errors.New("单个 TS 文件需要使用 DLNA 媒体反向代理")
		}
		format = model.TS
		media = s.passThrough(url, referer, "")
	case sources.MP4:
		if media, err = s.prepareMP4(ctx, url, referer); err != nil {
			return nil, err
		}
	default:
		s.probeDuration(url, referer)
		media = s.passThrough(url, referer, "")
	}
	s.setChoice(model.Original, format)
	return media, nil
}

func (s *Session) resolveYouTube(ctx context.Context) (Media, error) {
	var available []model.Choice
	formats := slices.DeleteFunc(model.OrderFormats(s.Preferred.Format, s.Allowed), func(f model.Format) bool {
		return f != model.DASH && f != model.HLS
	})
	for _, format := range formats {
		available = append(available, model.Choice{Quality: model.P720, Format: format}, model.Choice{Quality: model.P1080, Format: format})
	}
	choice, ok := model.SelectChoice(s.Preferred, available)
	if !ok {
		return nil, errors.New("YouTube 需要开启媒体反向代理或 HLS 播放")
	}
	source, err := sources.ResolveYouTube(ctx, s.Song, choice.Quality.TargetHeight())
	if err != nil {
		return nil, err
	}
	for _, format := range formats {
		var media Media
		if media, err = s.prepareSplit(ctx, source.VideoURL, source.AudioURL, source.Tracks, format); err != nil {
			continue
		}
		s.setChoice(source.Quality, format)
		if source.Duration > 0 {
			s.durations.Set(s.Song, source.Duration)
		}
		return media, nil
	}
	return nil, err
}

func (s *Session) resolveBilibili(ctx context.Context, video bilibili.Video) (Media, error) {
	remaining := slices.DeleteFunc(model.OrderFormats(s.Preferred.Format, s.Allowed), func(f model.Format) bool { return f == model.TS })
	err := errors.New("B 站没有可用的媒体格式")
	// 接口返回的实际格式可能已回退，准备失败后只尝试还没用过的格式。
	for len(remaining) > 0 {
		preferred := remaining[0]
		var source *bilibili.Media
		source, err = bilibili.ResolveMedia(ctx, video, model.Choice{Quality: s.Preferred.Quality, Format: preferred}, remaining)
		if err != nil {
			remaining = remaining[1:]
			continue
		}
		var media Media
		if source.URL != "" {
			media, err = s.prepareMP4(ctx, source.URL, upstream.Referer(source.URL))
		} else {
			media, err = s.prepareSplit(ctx, source.VideoURL, source.AudioURL, source.Tracks, source.Choice.Format)
		}
		if err == nil {
			s.setChoice(source.Choice.Quality, source.Choice.Format)
			return media, nil
		}
		remaining = slices.DeleteFunc(remaining, func(f model.Format) bool { return f == preferred || f == source.Choice.Format })
	}
	return nil, err
}

// prepareVOD 准备点播清单：能拼接时作为单个 TS，否则代理 HLS。
func (s *Session) prepareVOD(ctx context.Context, vod *hls.VOD) (Media, error) {
	err := errors.New("当前模式没有可用的点播格式，请开启 HLS 播放")
	for _, format := range model.OrderFormats(s.Preferred.Format, s.Allowed) {
		var media Media
		switch {
		case format == model.TS && !s.Local && !s.HLSDirect:
			media, err = s.joinTS(ctx, vod)
		case format == model.HLS:
			media, err = s.proxyVOD(ctx, vod)
		default:
			continue
		}
		if err == nil {
			s.durations.Set(s.Song, vod.Seconds())
			s.setChoice(vod.Quality, format)
			return media, nil
		}
	}
	return nil, err
}

// prepareSplit 准备音视频分轨：按 HLS 播放，或混合成一个可定位的 MP4。
func (s *Session) prepareSplit(ctx context.Context, videoURL, audioURL string, pair *hls.Tracks, format model.Format) (Media, error) {
	if format == model.HLS {
		if pair == nil {
			return nil, errors.New("媒体源缺少 HLS 所需的分段信息")
		}
		return s.prepareTracks(ctx, pair)
	}
	return s.prepareFile(ctx, func(ctx context.Context) (*virtualfile.File, error) {
		return mp4.PrepareDASH(ctx, videoURL, audioURL, s.audioDelay)
	})
}

// prepareMP4 没有声音偏移时直接转发上游文件。
func (s *Session) prepareMP4(ctx context.Context, url, referer string) (Media, error) {
	s.probeDuration(url, referer)
	if s.audioDelay == 0 || s.HLSDirect {
		media := s.passThrough(url, referer, virtualfile.MIMEMP4)
		media.adjustable = true
		return media, nil
	}
	return s.prepareFile(ctx, func(ctx context.Context) (*virtualfile.File, error) {
		return mp4.PrepareProgressive(ctx, url, referer, s.audioDelay)
	})
}

func (s *Session) passThrough(url, referer, mime string) *direct {
	return &direct{Remote: Remote{URL: url, Referer: referer}, mime: mime, player: PlayerNative}
}

func (s *Session) prepareFile(ctx context.Context, prepare func(context.Context) (*virtualfile.File, error)) (Media, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, prepareTimeout, errors.New("读取视频索引超时"))
	defer cancel()
	f, err := prepare(ctx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return nil, err
	}
	return s.newFile(f, "")
}

// probeDuration 在后台读取直接转发的文件的时长，不影响起播。
func (s *Session) probeDuration(url, referer string) {
	if s.HLSDirect || s.durations.Get(s.Song) > 0 {
		return
	}
	go func() {
		duration, err := mp4.Duration(s.ctx, url, referer)
		if err == nil {
			s.durations.Set(s.Song, int(duration/time.Second))
		} else if !s.Stopped() {
			logger.Debugf("无法读取视频时长：%v", err)
		}
	}()
}

// joinTS 把点播分片拼成单个 TS，设备只需要请求一个文件。
func (s *Session) joinTS(ctx context.Context, vod *hls.VOD) (Media, error) {
	joined, aligned, err := hls.ConcatTS(ctx, vod)
	if err != nil {
		if ctx.Err() == nil {
			logger.Debugf("不能拼接 TS：%v", err)
		}
		return nil, errors.New("无法拼接 TS，请在设置中开启「HLS 播放（实验性）」后重试")
	}
	f, err := s.newFile(joined, vod.Referer)
	if err != nil {
		return nil, err
	}
	if aligned && vod.FirstTS != nil {
		f.delay = s.detectDelay(func() (*hls.TSDelay, error) { return hls.NewCachedTSDelay(ctx, f.song, s.audioDelay) })
	}
	return f, nil
}

func (s *Session) proxyVOD(ctx context.Context, vod *hls.VOD) (Media, error) {
	proxy, err := hls.NewVODProxy(vod)
	if err != nil {
		return nil, err
	}
	media := &stream{source: proxy, audioDelay: s.audioDelay}
	if !s.HLSDirect && vod.FirstTS != nil {
		media.delay = s.detectDelay(func() (*hls.TSDelay, error) {
			return hls.NewTSDelay(ctx, vod.FirstTS, vod.Referer, s.audioDelay)
		})
	}
	return media, nil
}

// detectDelay 识别 TS 能否调整声音偏移。识别失败不影响播放，也不向界面报告未生效的偏移。
func (s *Session) detectDelay(detect func() (*hls.TSDelay, error)) *hls.TSDelay {
	delay, err := detect()
	if err != nil {
		logger.Debugf("此视频不能调整 TS 声音偏移：%v", err)
		return nil
	}
	return delay
}

func (s *Session) prepareTracks(ctx context.Context, pair *hls.Tracks) (Media, error) {
	playlists, err := hls.PrepareTracks(ctx, pair, !s.HLSDirect, s.audioDelay)
	if err != nil {
		return nil, err
	}
	return &tracks{playlists}, nil
}
