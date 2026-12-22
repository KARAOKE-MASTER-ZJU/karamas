// Package playlist 同步点歌房歌单，保护切歌期间的进度，并承载网页遥控的连接。
package playlist

import (
	"encoding/json"
	"errors"
	"strings"

	"karamas/core/bilibili"
	"karamas/core/log"
)

var logger = log.New("PLAYLIST")

// Song 歌单里的一首歌。歌单和 Gate 共享同一份，取得后不得修改。
type Song struct {
	// ID 旧版点歌台可能不提供，此时为空。
	ID string
	// URL 播放和比较用的地址；B 站视频统一为 BVxxx-page0。
	URL     string
	Title   string
	AddedBy string
}

// same 报告是否为歌单里的同一首歌。同一地址可以点两次，靠 ID 区分。
func same(a, b *Song) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.ID == b.ID && a.URL == b.URL
}

// songURL 把房间歌曲链接转成播放和比较用的地址。
func songURL(raw string) string {
	if video, err := bilibili.ParseVideo(raw); err == nil {
		return video.String()
	}
	_, id, ok := strings.Cut(raw, "bilibili://video/")
	if !ok {
		if strings.HasPrefix(raw, "http") {
			return raw
		}
		id = raw
	}
	return strings.NewReplacer("?", "-", "=", "").Replace(id)
}

type songJSON struct {
	ID      string `json:"id"`
	URL     string `json:"url"`
	Title   string `json:"title"`
	AddedBy string `json:"addedBy"`
}

func (s *songJSON) song() *Song {
	if s == nil || s.URL == "" {
		return nil
	}
	return &Song{ID: s.ID, URL: songURL(s.URL), Title: s.Title, AddedBy: strings.TrimSpace(s.AddedBy)}
}

// summary HTTP 全量歌单和 WebSocket 通知共同提供的播放状态。
type summary struct {
	hash          string
	singing, next *Song
	queued, sung  int
}

// parseList 解析 HTTP 返回的歌单，未变化时返回 nil。
func parseList(data []byte) (*summary, error) {
	var reply struct {
		Changed bool   `json:"changed"`
		Hash    string `json:"hash"`
		List    struct {
			Singing *songJSON         `json:"singing"`
			Queued  []songJSON        `json:"queued"`
			Sung    []json.RawMessage `json:"sung"`
		} `json:"list"`
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return nil, err
	}
	if !reply.Changed {
		return nil, nil
	}
	s := &summary{hash: reply.Hash, singing: reply.List.Singing.song(), queued: len(reply.List.Queued), sung: len(reply.List.Sung)}
	if s.queued > 0 {
		// 没有 ID 时无法确认房间切到的就是这首，不用于提前换歌。
		if next := reply.List.Queued[0].song(); next != nil && next.ID != "" {
			s.next = next
		}
	}
	return s, nil
}

var errInvalidSummary = errors.New("歌单摘要不完整")

// parseSummary 解析 WebSocket 通知携带的摘要。
func parseSummary(hash string, data []byte) (*summary, error) {
	var raw struct {
		Singing json.RawMessage `json:"singing"`
		Next    json.RawMessage `json:"next"`
		Queued  *int            `json:"queuedCount"`
		Sung    *int            `json:"sungCount"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	// null 明确表示没有这首歌。字段缺失或歌曲不完整时，不能据此清空播放状态。
	parse := func(data json.RawMessage) (*Song, error) {
		var s *songJSON
		if err := json.Unmarshal(data, &s); err != nil || s == nil {
			return nil, err
		}
		if s.ID == "" || s.URL == "" {
			return nil, errInvalidSummary
		}
		return s.song(), nil
	}
	singing, err1 := parse(raw.Singing)
	next, err2 := parse(raw.Next)
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	if hash == "" || raw.Queued == nil || raw.Sung == nil || *raw.Queued < 0 || *raw.Sung < 0 || (next != nil) != (*raw.Queued > 0) {
		return nil, errInvalidSummary
	}
	return &summary{hash, singing, next, *raw.Queued, *raw.Sung}, nil
}
