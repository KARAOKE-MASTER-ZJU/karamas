package engine

import (
	"context"
	"fmt"

	"karamas/core/bilibili"
	"karamas/core/playlist"
)

// CurrentParts 当前歌曲可选的分 P。
type CurrentParts struct {
	SongID string `json:"songId"`
	// SongURL 与播放状态使用同一地址格式，供页面校验结果所属的分 P。
	SongURL string          `json:"songUrl"`
	BVID    string          `json:"bvid"`
	Current int             `json:"currentPageIndex"`
	Parts   []bilibili.Part `json:"parts"`
}

// songParts 查询歌曲当前的分 P 和全部可选项。
func songParts(ctx context.Context, song *playlist.CurrentSong) (bilibili.Video, []bilibili.Part, error) {
	video, err := bilibili.ParseVideo(song.URL)
	if err != nil {
		return video, nil, &playlist.Error{Code: "UNSUPPORTED", Message: err.Error()}
	}
	parts, err := bilibili.Parts(ctx, video.BVID)
	if err != nil {
		return video, nil, &playlist.Error{Code: "UPSTREAM_ERROR", Message: err.Error()}
	}
	return video, parts, nil
}

// CurrentParts 查询当前歌曲的分 P，歌曲直接从点歌台读取。
func (e *Engine) CurrentParts(ctx context.Context) (*CurrentParts, error) {
	ctx, cancel := e.bind(ctx)
	defer cancel()
	song, err := e.playlist.CurrentSong(ctx)
	if err != nil {
		return nil, err
	}
	video, parts, err := songParts(ctx, song)
	if err != nil {
		return nil, err
	}
	if video.Page >= len(parts) {
		return nil, &playlist.Error{Code: "INVALID_PART", Message: "当前分 P 已不存在"}
	}
	return &CurrentParts{song.ID, video.String(), video.BVID, video.Page, parts}, nil
}

// SelectPart 把当前歌曲改到指定分 P；已在播放该分 P 时返回 false。
func (e *Engine) SelectPart(ctx context.Context, songID string, page int) (bool, error) {
	ctx, cancel := e.command(ctx)
	defer cancel()
	song, err := e.playlist.CurrentSong(ctx)
	if err != nil {
		return false, err
	}
	// 先核对歌曲：换成的歌可能没有分 P，查询它只会得到无关的错误。
	if song.ID != songID {
		return false, &playlist.Error{Code: "STALE_CONTEXT", Message: "当前歌曲已切换，请重新选择分 P"}
	}
	video, parts, err := songParts(ctx, song)
	if err != nil {
		return false, err
	}
	if page < 0 || page >= len(parts) {
		return false, &playlist.Error{Code: "INVALID_PART", Message: "分 P 超出范围"}
	}
	if page == video.Page {
		return false, nil
	}
	url := fmt.Sprintf("bilibili://video/%s?page=%d", video.BVID, page)
	return true, e.playlist.EditCurrentPart(ctx, song, url)
}
