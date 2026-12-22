package dlna

import (
	"strings"
	"time"

	"karamas/core/cast"
)

const (
	oldProgressWindow = 3 * time.Second
	// 保护期内新媒体进度相对起播位置加已过时间的容差（秒）。
	startTolerance       = 2
	pauseDetectionWindow = 3 * time.Second
)

// playback 按播放版本校验设备查询结果，再交给共用计时器校正。不含锁，由持有者保护。
type playback struct {
	timeline cast.Timeline
	revision uint64
	uri      string
	// 起播位置和时刻，用于识别保护期内属于新媒体的进度。
	startPosition int
	startedAt     time.Time
	protected     bool
	// 上次变化的设备位置，nil 表示尚未观察到。
	observed   *int
	observedAt time.Time
}

// beginSong 换歌时清除上一首的进度，直到新媒体起播。
func (p *playback) beginSong() { *p = playback{revision: p.revision + 1} }

func (p *playback) start(uri string, position int) {
	p.uri = uri
	p.timeline.Update(&position, new(true))
	p.timeline.Confirm(0)
	p.startPosition, p.startedAt, p.protected = position, time.Now(), true
	p.observed = nil
	p.revision++
}

func (p *playback) update(position *int, playing *bool) {
	p.timeline.Update(position, playing)
	p.observed = nil
	p.revision++
}

// queryRevision 返回发起设备查询时的版本，没有播放时 ok 为 false。
func (p *playback) queryRevision() (revision uint64, ok bool) {
	_, ok = p.timeline.Snapshot()
	return p.revision, ok
}

func (p *playback) queryFailed(revision uint64) {
	if p.revision == revision {
		p.observed = nil
	}
}

// report 写入查询结果，返回播放状态是否变化。
func (p *playback) report(revision uint64, at position) (changed bool) {
	if p.revision != revision {
		return false
	}
	if uri := at.uri; strings.TrimSpace(uri) != "" && uri != "NOT_IMPLEMENTED" && uri != p.uri {
		logger.Tracef("忽略其他媒体的 DLNA 进度：expected=%s, position=%+v", p.uri, at)
		return false
	}
	// 部分设备换媒体后先上报新的 TrackURI，RelTime 和 TrackDuration 仍属于上一首，
	// 保护期内只采用不超过起播位置加已过时间的进度。
	if p.protected {
		elapsed := time.Since(p.startedAt)
		limit := p.startPosition + int((elapsed+time.Second-1)/time.Second) + startTolerance
		if elapsed < oldProgressWindow && (at.current == nil || *at.current > limit) {
			return false
		}
		p.protected = false
	}
	before, _ := p.timeline.Snapshot()
	switch {
	case at.current == nil:
		p.observed = nil
	case p.observed != nil && *p.observed == *at.current:
		if time.Since(p.observedAt) >= pauseDetectionWindow {
			p.timeline.Update(at.current, new(false))
		}
	default:
		if p.observed != nil {
			p.timeline.Update(at.current, new(true))
		}
		p.observed, p.observedAt = at.current, time.Now()
	}
	p.timeline.Report(at.current, &at.total, nil)
	after, _ := p.timeline.Snapshot()
	return after.Playing != before.Playing
}
