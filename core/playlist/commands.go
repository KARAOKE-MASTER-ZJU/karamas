package playlist

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
	"uuid"

	"karamas/core/config"
	"karamas/core/upstream"
)

// retryInterval 拉取歌单和切歌请求的重试间隔。
const retryInterval = time.Second

// reply 点歌台的完整响应。
type reply struct {
	status string
	code   int
	body   []byte
}

func (r *reply) ok() bool { return r.code/100 == 2 }

// request 请求点歌台并读完响应，body 为 nil 时用 GET。单次请求受 PlaylistTimeout 限制。
func (m *Manager) request(ctx context.Context, endpoint string, body any, header http.Header) (*reply, error) {
	ctx, cancel := context.WithTimeout(ctx, config.PlaylistTimeout)
	defer cancel()
	method, content := http.MethodGet, []byte(nil)
	if body != nil {
		var err error
		method = http.MethodPost
		if content, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(content))
	if err != nil {
		return nil, fmt.Errorf("点歌台地址无效：%w", err)
	}
	if header != nil {
		req.Header = header
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := Do(req)
	if err != nil {
		return nil, describe(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		if upstream.IsTimeout(err) {
			return nil, fmt.Errorf("读取响应超时：%w", err)
		}
		return nil, fmt.Errorf("读取响应失败：%w", err)
	}
	return &reply{resp.Status, resp.StatusCode, data}, nil
}

func describe(err error) error {
	err = upstream.StripURL(err)
	if upstream.IsTimeout(err) {
		return fmt.Errorf("请求点歌台超时：%w", err)
	}
	if e, ok := errors.AsType[*net.OpError](err); ok && e.Op == "dial" {
		return fmt.Errorf("连接点歌台失败：%w", err)
	}
	return fmt.Errorf("发送请求失败：%w", err)
}

// sleep 等待一段时间，ctx 先结束时返回其原因。
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-timer.C:
		return nil
	}
}

// SwitchSong 请求点歌台切到下一首或上一首，设备播放由后续同步处理。
func (m *Manager) SwitchSong(ctx context.Context, next bool) error {
	_, err := m.switchSong(ctx, next, m.currentHash(), uuid.New().String())
	return err
}

// switchUntilAnswered 请求切到下一首，暂时失败时重试，直到点歌台确认或拒绝。
// 重试沿用同一个 request-id，点歌台据此忽略重复切歌。
func (m *Manager) switchUntilAnswered(ctx context.Context, hash string) error {
	id := uuid.New().String()
	for {
		retry, err := m.switchSong(ctx, true, hash, id)
		if err == nil || !retry || ctx.Err() != nil {
			return err
		}
		logger.Warnf("自动切歌暂时失败，1 秒后用原请求重试: %v", err)
		if err := sleep(ctx, retryInterval); err != nil {
			return err
		}
	}
}

// switchSong 发送一次切歌请求，retry 表示失败是暂时的。
func (m *Manager) switchSong(ctx context.Context, next bool, hash, id string) (retry bool, err error) {
	path := "prevSong"
	if next {
		path = "nextSong"
	}
	r, err := m.request(ctx, m.endpoint(path, nil), map[string]string{"idArrayHash": hash}, http.Header{"Request-Id": {id}})
	if err != nil {
		return true, err
	}
	if !r.ok() {
		return r.code >= 500 || r.code == http.StatusRequestTimeout || r.code == http.StatusTooManyRequests,
			fmt.Errorf("请求失败: HTTP %s", r.status)
	}
	var result struct{ Pending, Success bool }
	if err := json.Unmarshal(r.body, &result); err != nil {
		return true, fmt.Errorf("解析JSON失败: %w", err)
	}
	// 重复请求时，新版点歌台重放首次结果，以 success 为准；首次仍在处理时稍后再试。
	// 旧版点歌台只回 duplicated，无法区分首次是否生效，按未确认处理。
	if result.Pending {
		return true, errors.New("点歌台仍在处理同一请求")
	}
	if !result.Success {
		return false, fmt.Errorf("请求失败: %s", r.body)
	}
	return false, nil
}

// Error 带错误码的房间操作错误，错误码与页面约定一致。
type Error struct{ Code, Message string }

func (e *Error) Error() string { return e.Message }

// CurrentSong 直接从点歌台读取的当前歌曲。
type CurrentSong struct{ ID, URL, Title, RoomHash string }

// CurrentSong 读取当前歌曲，不影响后台同步。
func (m *Manager) CurrentSong(ctx context.Context) (*CurrentSong, error) {
	r, err := m.request(ctx, m.endpoint("songListInfo", nil), nil, nil)
	if err != nil {
		return nil, &Error{"ROOM_ERROR", err.Error()}
	}
	if !r.ok() {
		return nil, &Error{"ROOM_ERROR", "请求失败，状态码: " + r.status}
	}
	var room struct {
		Changed bool
		Hash    *string
		List    *struct {
			Singing *struct{ ID, URL, Title *string }
		}
	}
	if json.Unmarshal(r.body, &room) != nil || !room.Changed || room.List == nil {
		return nil, &Error{"ROOM_ERROR", "无效的房间响应"}
	}
	song := room.List.Singing
	if song == nil {
		return nil, &Error{"NO_CURRENT_SONG", "当前没有歌曲"}
	}
	if song.ID == nil || song.URL == nil || song.Title == nil || room.Hash == nil {
		return nil, &Error{"ROOM_ERROR", "房间歌曲字段不完整"}
	}
	return &CurrentSong{*song.ID, *song.URL, *song.Title, *room.Hash}, nil
}

// EditCurrentPart 把当前歌曲改到另一个分 P。设备播放由后续同步处理。
func (m *Manager) EditCurrentPart(ctx context.Context, song *CurrentSong, targetURL string) error {
	const unknown = "RESULT_UNKNOWN"
	send := func(path string, body any) (*reply, error) {
		r, err := m.request(ctx, m.endpoint(path, nil), body, nil)
		if err != nil {
			return nil, &Error{unknown, "修改分 P 时连接异常，请刷新确认是否生效：" + err.Error()}
		}
		return r, nil
	}
	// editSong 按歌曲 ID 修改，切歌期间提交也只改这首歌。
	r, err := send("editSong", map[string]any{"songId": song.ID, "patch": map[string]string{"url": targetURL}})
	// TODO(legacy-song-edit) 已弃用：点歌台 v0.8.0 及更早版本没有 /api/editSong。
	// 不再兼容这些版本后，删除此回退和 CurrentSong 的 Title、RoomHash。
	if err == nil && r.code == http.StatusNotFound {
		r, err = send("editCurrentSong", map[string]any{
			"idArrayHash": song.RoomHash,
			"song":        map[string]string{"id": song.ID, "title": song.Title, "url": targetURL},
		})
	}
	if err != nil {
		return err
	}
	if !r.ok() {
		code := "ROOM_ERROR"
		if r.code >= 500 {
			code = unknown
		}
		return &Error{code, "修改分 P 请求失败：HTTP " + r.status + "，请刷新确认"}
	}
	var result struct {
		Success   *bool
		Code, Msg string
	}
	if err := json.Unmarshal(r.body, &result); err != nil {
		return &Error{unknown, "读取分 P 修改结果失败，请刷新确认是否生效：" + err.Error()}
	}
	if result.Success == nil {
		return &Error{unknown, "房间返回异常，请刷新确认分 P 是否生效"}
	}
	if *result.Success {
		return nil
	}
	failure := &Error{"ROOM_ERROR", "修改被拒绝，请重试"}
	if result.Code == "REJECT" {
		failure = &Error{"STALE_CONTEXT", "歌单已变化，请重试"}
	}
	if result.Msg != "" {
		failure.Message = result.Msg
	}
	return failure
}

// fetch 请求一次歌单，未变化时返回 nil。
func (m *Manager) fetch(ctx context.Context) (*summary, error) {
	r, err := m.request(ctx, m.endpoint("songListInfo", url.Values{"lastHash": {m.currentHash()}}), nil, nil)
	if err != nil {
		return nil, err
	}
	if !r.ok() {
		return nil, fmt.Errorf("请求失败，状态码: %s", r.status)
	}
	update, err := parseList(r.body)
	if err != nil {
		return nil, fmt.Errorf("解析JSON失败: %w", err)
	}
	return update, nil
}
