package mp4

import (
	"context"
	"sync/atomic"
	"time"

	"karamas/core/log"
	"karamas/core/media/virtualfile"
	"karamas/core/parallel"
	"karamas/core/upstream"
)

const (
	sourcePrefix     = 64 << 10
	prepareTimeout   = time.Minute
	fragmentParallel = 8
	maxTrackMetadata = 64 << 20
)

var logger = log.New("DLNA1080")

// openSource 用一次 Range 请求同时取得文件长度和开头的数据。
func openSource(ctx context.Context, url string) (*source, error) {
	data, total, err := upstream.FetchSized(ctx, url, upstream.Range{End: sourcePrefix})
	if err != nil {
		return nil, err
	}
	return &source{url: url, total: total, data: data}, nil
}

// metadata 读取一个元数据 box 的全部内容。
func (s *source) metadata(ctx context.Context, extent upstream.Range) ([]byte, error) {
	if extent.Len() > maxMetadata {
		return nil, upstream.Invalid("MP4 元数据超出上限")
	}
	return s.read(ctx, extent)
}

// trackMetadata 一条 DASH 分轨的初始化信息和全部分片元数据。
type trackMetadata struct {
	ftyp, moov []byte
	total      int64
	fragments  []*Fragment
}

func loadTrack(ctx context.Context, url, name string) (*trackMetadata, error) {
	started := time.Now()
	src, err := openSource(ctx, url)
	if err != nil {
		return nil, err
	}
	track := &trackMetadata{total: src.total}
	var index *Index
	rest := upstream.Range{End: src.total}
	for range 32 {
		kind, _, extent, err := src.boxAt(ctx, rest)
		if err != nil {
			return nil, err
		}
		rest.Start = extent.End
		var data []byte
		switch kind {
		case "ftyp", "moov", "sidx":
			if data, err = src.metadata(ctx, extent); err != nil {
				return nil, err
			}
		case "moof", "mdat":
			return nil, upstream.Invalid("DASH 分轨在媒体数据前没有分片索引")
		}
		switch kind {
		case "ftyp":
			track.ftyp = data
		case "moov":
			track.moov = data
		case "sidx":
			if index, err = ParseIndex(data, extent.Start, src.total); err != nil {
				return nil, err
			}
		}
		if index != nil {
			break
		}
	}
	if track.ftyp == nil || track.moov == nil || index == nil {
		return nil, upstream.Invalid("DASH 分轨的初始化信息不完整")
	}
	initialized := time.Now()
	track.fragments = make([]*Fragment, len(index.Segments))
	var size atomic.Int64
	err = parallel.Each(ctx, fragmentParallel, len(index.Segments), func(ctx context.Context, i int) error {
		f, err := LoadFragment(ctx, url, src.total, index.Segments[i].Range, nil)
		if err != nil {
			return err
		}
		// 只保留 moof，释放一同读取的媒体数据。
		f.Moof = append([]byte(nil), f.Moof...)
		if size.Add(int64(len(f.Moof))) > maxTrackMetadata {
			return upstream.Invalid("分轨元数据超出上限")
		}
		track.fragments[i] = f
		return nil
	})
	if err != nil {
		return nil, err
	}
	logger.Infof("DASH 轨道索引就绪: track=%s, initialization_ms=%d, fragments_ms=%d, fragments=%d, metadata_bytes=%d",
		name, initialized.Sub(started).Milliseconds(), time.Since(initialized).Milliseconds(), len(track.fragments), size.Load())
	return track, nil
}

// PrepareDASH 把 DASH 分轨映射成一个可定位的普通 MP4，只下载元数据。来源 0 为视频，1 为音频。
// audioDelay 是声音偏移毫秒数，正值延后声音，负值延后画面。
func PrepareDASH(ctx context.Context, videoURL, audioURL string, audioDelay int) (*virtualfile.File, error) {
	ctx, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	started := time.Now()
	var video, audio *trackMetadata
	err := parallel.Do(ctx,
		func(ctx context.Context) (err error) { video, err = loadTrack(ctx, videoURL, "video"); return },
		func(ctx context.Context) (err error) { audio, err = loadTrack(ctx, audioURL, "audio"); return },
	)
	if err != nil {
		return nil, err
	}
	fetched := time.Now()
	b, err := newBuilder(video.ftyp, video.moov, audioDelay)
	if err != nil {
		return nil, err
	}
	if err := b.addSource(1, audio.moov); err != nil {
		return nil, err
	}
	for i, track := range []*trackMetadata{video, audio} {
		for _, f := range track.fragments {
			if err := b.addFragment(i, f); err != nil {
				return nil, err
			}
		}
	}
	file, err := b.finish([]virtualfile.Source{{URL: videoURL, Size: video.total}, {URL: audioURL, Size: audio.total}})
	if err != nil {
		return nil, err
	}
	logger.Infof("可定位 MP4 索引准备完成: elapsed_ms=%d, fetch_ms=%d, build_ms=%d, fragments=%d, header_bytes=%d, file_bytes=%d",
		time.Since(started).Milliseconds(), fetched.Sub(started).Milliseconds(), time.Since(fetched).Milliseconds(), len(video.fragments)+len(audio.fragments), len(file.Prefix), file.Size)
	return file, nil
}
