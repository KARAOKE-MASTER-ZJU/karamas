package hls

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	"karamas/core/log"
	"karamas/core/media/mp4"
	"karamas/core/parallel"
	"karamas/core/upstream"
)

var logger = log.New("HLS")

const (
	prepareBudget = time.Minute
	readBudget    = 20 * time.Second
	// 单次读取的期限，在播放器的加载时限内留出重试、换线和重新取源的时间。
	attemptTimeout = 3 * time.Second
)

// Playlists 由 DASH 分轨生成的 HLS 清单。
type Playlists struct {
	master, video, audio string
	headers              string
	// 设备直连上游时为 nil。
	videoSource, audioSource *Source
}

// Playlist 返回指定名称的清单，不存在时 ok 为 false。
func (p *Playlists) Playlist(name string) (text string, ok bool) {
	switch name {
	case "master.m3u8":
		return p.master, true
	case "video.m3u8":
		return p.video, true
	case "audio.m3u8":
		return p.audio, true
	}
	return "", false
}

// Source 返回本机代理的分轨，不存在或由设备直连时为 nil。
func (p *Playlists) Source(name string) *Source {
	switch name {
	case "video.mp4":
		return p.videoSource
	case "audio.mp4":
		return p.audioSource
	}
	return nil
}

// RequestHeaders 返回 Kodi 等接收端附在地址后的请求选项，用来把防盗链请求头传给上游。
func (p *Playlists) RequestHeaders() string { return p.headers }

// PrepareTracks 读取两条分轨的索引并生成清单。proxy 为真时媒体经本机代理，清单不含上游地址；
// 声音偏移只在代理时生效，正值延后声音，负值延后画面。
func PrepareTracks(ctx context.Context, tracks *Tracks, proxy bool, audioDelay int) (*Playlists, error) {
	started := time.Now()
	videoDelay := 0
	if !proxy {
		audioDelay = 0
	} else if audioDelay < 0 {
		videoDelay, audioDelay = -audioDelay, 0
	}
	p := &Playlists{}
	load := func(track *Track, name string, delay int, text *string, source **Source) func(context.Context) error {
		return func(ctx context.Context) error {
			s, index, err := newSource(ctx, track, delay)
			if err != nil {
				return err
			}
			if proxy {
				*source = s
			} else {
				name = s.track.URLs[0]
			}
			*text = trackPlaylist(track, name, index)
			return nil
		}
	}
	err := parallel.Do(ctx,
		load(tracks.Video, "video.mp4", videoDelay, &p.video, &p.videoSource),
		load(tracks.Audio, "audio.mp4", audioDelay, &p.audio, &p.audioSource),
	)
	if err != nil {
		return nil, err
	}
	if p.master, err = MasterPlaylist(tracks.Video.Codecs, tracks.Audio.Codecs, tracks.Video.Bandwidth+tracks.Audio.Bandwidth); err != nil {
		return nil, err
	}
	first := tracks.Video.URLs[0]
	p.headers = url.Values{"Referer": {upstream.Referer(first)}, "User-Agent": {upstream.UserAgent(first)}}.Encode()
	logger.Infof("HLS 清单就绪: proxy=%t, elapsed_ms=%d", proxy, time.Since(started).Milliseconds())
	return p, nil
}

// MasterPlaylist 生成音视频分离的主清单，点播与直播共用。
func MasterPlaylist(video, audio string, bandwidth int64) (string, error) {
	if !codecsPattern.MatchString(video) || !codecsPattern.MatchString(audio) {
		return "", upstream.Invalid("HLS 编码描述无效")
	}
	return fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:7\n"+
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",NAME=\"audio\",DEFAULT=YES,AUTOSELECT=YES,URI=\"audio.m3u8\"\n"+
		"#EXT-X-STREAM-INF:BANDWIDTH=%d,CODECS=\"%s,%s\",AUDIO=\"audio\"\nvideo.m3u8\n", max(bandwidth, 1), video, audio), nil
}

func trackPlaylist(track *Track, media string, index *mp4.Index) string {
	target := 1
	for _, s := range index.Segments {
		target = max(target, int(math.Ceil(index.Seconds(s))))
	}
	var out strings.Builder
	fmt.Fprintf(&out, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-MAP:URI=\"%s\",BYTERANGE=\"%d@%d\"\n",
		target, media, track.Init.Len(), track.Init.Start)
	for _, s := range index.Segments {
		fmt.Fprintf(&out, "#EXTINF:%.8f,\n#EXT-X-BYTERANGE:%d@%d\n%s\n", index.Seconds(s), s.Len(), s.Start, media)
	}
	out.WriteString("#EXT-X-ENDLIST\n")
	return out.String()
}

// loadIndex 读取分轨的 sidx 和文件长度。
func loadIndex(ctx context.Context, track *Track, url string) (data []byte, total int64, err error) {
	data, total, err = upstream.FetchSized(ctx, url, track.Index)
	if err == nil && (int64(len(data)) != track.Index.Len() || track.Init.End > total) {
		err = upstream.Invalid("媒体索引范围不匹配")
	}
	return data, total, err
}
