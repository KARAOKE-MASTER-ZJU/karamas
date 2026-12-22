// Package bilibili 访问 B 站接口：视频信息、清晰度、取源、扫码登录和投屏设备。
// 投屏控制在 core/cast/bilibili。
package bilibili

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"karamas/core/config"
	"karamas/core/media/hls"
	"karamas/core/model"
	"karamas/core/upstream"
)

// MediaQualities 查询 DLNA 和本机播放可用的清晰度与取源方式，不下载媒体。
func MediaQualities(ctx context.Context, song string) ([]model.MediaQuality, error) {
	started := time.Now()
	video, err := ParseVideo(song)
	if err != nil {
		return nil, err
	}
	part, err := video.Part(ctx)
	if err != nil {
		return nil, err
	}
	// 每个分 P 固定查一次 DASH、一次 MP4，不按清晰度逐档请求。
	dash, mp4, dashErr, _ := requestBoth(ctx, video.BVID, part.CID, model.P1080, true, true)
	if dash == nil && mp4 == nil {
		return nil, dashErr
	}
	items, err := mergeQualities(dash, mp4)
	if dashErr != nil {
		if !slices.ContainsFunc(items, func(q model.MediaQuality) bool { return len(q.Formats) > 0 }) {
			return nil, dashErr
		}
		logger.Warnf("DASH 清晰度查询失败，只列出 MP4：bvid=%s，错误=%v", video.BVID, dashErr)
	}
	if err != nil {
		return nil, err
	}
	logger.Infof("清晰度查询完成：bvid=%s，page=%d，档位数=%d，耗时=%dms", video.BVID, video.Page+1, len(items), time.Since(started).Milliseconds())
	return items, nil
}

// requestBoth 并行查询 DASH 和 MP4，不需要的一项返回 nil。
func requestBoth(ctx context.Context, bvid string, cid uint64, qn model.Quality, wantDASH, wantMP4 bool) (dash, mp4 *playURL, dashErr, mp4Err error) {
	var wg sync.WaitGroup
	if wantDASH {
		wg.Go(func() { dash, dashErr = requestDASH(ctx, bvid, cid, qn) })
	}
	if wantMP4 {
		wg.Go(func() { mp4, mp4Err = requestMP4(ctx, bvid, cid, qn) })
	}
	wg.Wait()
	return
}

// Media 取源结果。URL 非空时为完整 MP4，否则为 DASH 分轨。
type Media struct {
	Choice             model.Choice
	URL                string
	VideoURL, AudioURL string
	// Tracks 生成 HLS 清单所需的信息；接口未提供分段信息时为 nil。
	Tracks *hls.Tracks
}

// ResolveMedia 在 allowed 范围内取源；返回的 Choice 可能与 preferred 不同。
func ResolveMedia(ctx context.Context, video Video, preferred model.Choice, allowed []model.Format) (*Media, error) {
	started := time.Now()
	part, err := video.Part(ctx)
	if err != nil {
		return nil, err
	}
	cidTime := time.Since(started)
	media, err := resolve(ctx, video, part.CID, preferred, allowed)
	mediaLogger.Infof("B站媒体解析完成: bvid=%s, 目标=(%d, %s), cid_ms=%d, playurl_ms=%d, success=%t",
		video.BVID, preferred.Quality, preferred.Format, cidTime.Milliseconds(), (time.Since(started) - cidTime).Milliseconds(), err == nil)
	return media, err
}

func resolve(ctx context.Context, video Video, cid uint64, preferred model.Choice, allowed []model.Format) (*Media, error) {
	if _, ok := model.QualityFromQN(uint32(preferred.Quality)); !ok {
		return nil, errors.New("不支持的清晰度")
	}
	wantMP4 := slices.Contains(allowed, model.MP4)
	wantDASH := slices.Contains(allowed, model.DASH) || slices.Contains(allowed, model.HLS)
	dash, mp4, dashErr, mp4Err := requestBoth(ctx, video.BVID, cid, preferred.Quality, wantDASH, wantMP4)
	if dash == nil && mp4 == nil {
		if dashErr != nil && mp4Err != nil {
			return nil, fmt.Errorf("MP4：%w；DASH：%w", mp4Err, dashErr)
		}
		if err := errors.Join(mp4Err, dashErr); err != nil {
			return nil, err
		}
		return nil, errUnavailable(preferred.Quality)
	}
	items, err := mergeQualities(dash, mp4)
	if err != nil {
		return nil, err
	}
	var points []model.Choice
	for _, item := range items {
		for _, f := range item.Formats {
			if slices.Contains(allowed, f) {
				points = append(points, model.Choice{Quality: model.Quality(item.QN), Format: f})
			}
		}
	}
	selected, ok := model.SelectChoice(preferred, points)
	if !ok {
		return nil, errUnavailable(preferred.Quality)
	}
	if selected != preferred {
		mediaLogger.Infof("选档回退: bvid=%s, 目标=(%d, %s), 本首=(%d, %s)",
			video.BVID, preferred.Quality, preferred.Format, selected.Quality, selected.Format)
	}
	if selected.Format != model.MP4 {
		return resolveDASH(ctx, video, cid, dash, selected)
	}
	if mp4.Quality != uint32(selected.Quality) {
		// 仅在最终选中其他 MP4 档位时补取该地址，不逐档探测。
		if mp4, err = requestMP4(ctx, video.BVID, cid, selected.Quality); err != nil {
			return nil, err
		}
	}
	return resolveMP4(ctx, video, mp4, selected)
}

func errUnavailable(q model.Quality) error {
	return fmt.Errorf("没有符合模式和清晰度要求的媒体，目标为 %s", q.Label())
}

func resolveMP4(ctx context.Context, video Video, data *playURL, selected model.Choice) (*Media, error) {
	file, err := data.mp4File()
	if err != nil {
		return nil, err
	}
	if data.Quality != uint32(selected.Quality) {
		return nil, errors.New("B站取源返回的清晰度已变化，请重试")
	}
	address, err := selectURL(ctx, file)
	if err != nil {
		return nil, err
	}
	mediaLogger.Infof("选中完整 MP4: bvid=%s, qn=%d", video.BVID, selected.Quality)
	return &Media{Choice: selected, URL: address}, nil
}

func resolveDASH(ctx context.Context, v Video, cid uint64, data *playURL, selected model.Choice) (*Media, error) {
	qn := uint32(selected.Quality)
	video, audio, err := data.tracks(qn)
	if err != nil {
		return nil, err
	}
	// HLS 用实际索引请求选 CDN，避免单字节探测成功后丢掉备用地址。
	videoURL, audioURL := video.urls()[0], audio.urls()[0]
	if selected.Format == model.DASH {
		probe, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		var wg sync.WaitGroup
		pick := func(t *track, address *string) {
			u, err := selectURL(probe, t)
			if err != nil {
				cancel(err)
				return
			}
			*address = u
		}
		wg.Go(func() { pick(video, &videoURL) })
		wg.Go(func() { pick(audio, &audioURL) })
		wg.Wait()
		if err := context.Cause(probe); err != nil {
			return nil, err
		}
	}
	tracks := hlsTracks(video, audio, videoURL, audioURL)
	if tracks != nil {
		tracks.Video.Refresh = trackSource{v.BVID, cid, selected.Quality, video.ID, video.CodecID, false}.refresh
		tracks.Audio.Refresh = trackSource{v.BVID, cid, selected.Quality, audio.ID, audio.CodecID, true}.refresh
	}
	mediaLogger.Infof("选中 DASH 轨道: bvid=%s, video_id=%d, codec=%s, %dx%d, audio_id=%d",
		v.BVID, qn, video.Codecs, video.Width, video.Height, audio.ID)
	return &Media{Choice: selected, VideoURL: videoURL, AudioURL: audioURL, Tracks: tracks}, nil
}

// trackSource 记住轨道的编码和身份，地址失效后重新取到的必须是同一条，否则原清单的 Range 会指向另一份媒体。
type trackSource struct {
	bvid        string
	cid         uint64
	qn          model.Quality
	id, codecID uint32
	audio       bool
}

func (s trackSource) refresh(ctx context.Context) (*hls.Track, error) {
	data, err := requestDASH(ctx, s.bvid, s.cid, s.qn)
	if err != nil {
		return nil, err
	}
	return s.find(data)
}

func (s trackSource) find(data *playURL) (*hls.Track, error) {
	tracks := data.DASH.Video
	if s.audio {
		tracks = data.DASH.Audio
	}
	i := slices.IndexFunc(tracks, func(t track) bool { return t.ID == s.id && t.CodecID == s.codecID })
	if i < 0 {
		return nil, errors.New("重新取源后原来的 DASH 轨道已不可用")
	}
	if urls := tracks[i].urls(); len(urls) > 0 {
		if result := tracks[i].hls(urls[0]); result != nil {
			result.Refresh = s.refresh
			return result, nil
		}
	}
	return nil, errors.New("重新取源未返回有效的 HLS 轨道")
}

// selectURL 选定可用的 CDN，索引准备、后续分片和设备直连共用该地址。
func selectURL(ctx context.Context, t *track) (string, error) {
	err := errors.New("没有有效的媒体地址")
	for _, address := range t.urls() {
		if err = probeURL(ctx, address); err == nil {
			return address, nil
		}
		if ctx.Err() != nil {
			return "", context.Cause(ctx)
		}
		u, _ := url.Parse(address)
		mediaLogger.Warnf("B站媒体 CDN 不可用: endpoint=%s, error=%v", u.Host, err)
	}
	return "", fmt.Errorf("B站媒体 CDN 均不可用：%w", err)
}

// probeURL 读取第一个字节，确认地址有效并支持 Range。
func probeURL(ctx context.Context, address string) error {
	ctx, cancel := context.WithTimeout(ctx, config.ProxyConnectTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return upstream.StripURL(err)
	}
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("Referer", upstream.Referer(address))
	req.Header.Set("User-Agent", upstream.UserAgent(address))
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := upstream.Client.Do(req)
	if err != nil {
		return upstream.StripURL(err)
	}
	defer resp.Body.Close()
	size, ok := strings.CutPrefix(resp.Header.Get("Content-Range"), "bytes 0-0/")
	if total, err := strconv.ParseInt(size, 10, 64); resp.StatusCode != http.StatusPartialContent || !ok || err != nil || total <= 0 {
		return fmt.Errorf("媒体未返回有效的字节范围：HTTP %d", resp.StatusCode)
	}
	if n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 2)); err != nil {
		return upstream.StripURL(err)
	} else if n != 1 {
		return errors.New("媒体范围响应长度不符")
	}
	return nil
}
