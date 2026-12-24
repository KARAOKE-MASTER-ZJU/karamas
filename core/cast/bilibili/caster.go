// Package bilibili 控制小电视投屏，并接收设备回传的播放状态。
package bilibili

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
	"uuid"

	"karamas/core/bilibili"
	"karamas/core/cast"
	"karamas/core/log"
	"karamas/core/model"
	"karamas/core/upstream"
)

const commandEndpoint = bilibili.APIHost + "/x/tv/stream/cmd"

var logger = log.New("BILIBILI")

// command 云投屏命令编号，设备回传沿用同一套编号。
type command int64

const (
	cmdPlay       command = 1
	cmdSeek       command = 4
	cmdPause      command = 5
	cmdResume     command = 6
	cmdStop       command = 7
	cmdVolumeUp   command = 8
	cmdDanmaku    command = 9
	cmdQuality    command = 10
	cmdVolumeDown command = 12
	// cmdDuration 只出现在设备回传里。
	cmdDuration command = 13
)

var commandNames = map[command]string{
	cmdPlay:       "播放歌曲",
	cmdSeek:       "定位",
	cmdPause:      "暂停",
	cmdResume:     "继续播放",
	cmdStop:       "停止播放",
	cmdVolumeUp:   "调高音量",
	cmdDanmaku:    "设置弹幕",
	cmdQuality:    "设置清晰度",
	cmdVolumeDown: "调低音量",
}

// playback 一次投屏。编号随命令发给设备，设备回传时带回，用来分辨回传属于哪一次投屏。
type playback struct {
	id       string
	aid, cid uint64
	// timeline 和 fallback 由 caster.mu 保护。
	timeline cast.Timeline
	// fallback 暂停、继续或定位等待响应时，不计这条命令的计时；命令失败后换回它。
	fallback *cast.Timeline
}

// correct 按设备的确认和回传更新计时，命令失败后换回的计时也要更新。
func (p *playback) correct(update func(*cast.Timeline)) {
	update(&p.timeline)
	if p.fallback != nil {
		update(p.fallback)
	}
}

type caster struct {
	cast.Unsupported
	token  string
	mid    uint64
	device string
	sender string

	// ctx 在 Close 后取消，结束后台接收。
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	active    *playback
	receiving bool
	quality   model.Quality
	danmaku   bool
}

// NewCaster 创建投屏器并开始接收设备回传，Close 停止接收。
func NewCaster(session *bilibili.Session, deviceBUVID, senderBUVID string, quality model.Quality) cast.Caster {
	c := &caster{token: session.AccessToken, mid: session.MID, device: deviceBUVID, sender: senderBUVID, quality: quality}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.receive()
	return c
}

func (c *caster) Kind() cast.Kind { return cast.Bilibili }

func (c *caster) Capabilities() cast.Capabilities { return cast.Capabilities{Seek: true} }

func (c *caster) Close() { c.cancel() }

func (c *caster) PlaySong(ctx context.Context, song string) error {
	video, err := bilibili.ParseVideo(song)
	if err != nil {
		return cast.ErrUnsupported
	}
	part, err := video.Part(ctx)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err != nil {
		err = fmt.Errorf("[Bilibili] 获取曲目信息失败：BV=%s，page=%d，错误=%w", video.BVID, video.Page, err)
		logger.Errorf("%v", err)
		return err
	}
	p := &playback{id: uuid.New().String(), aid: video.AID(), cid: part.CID}
	logger.Infof("[Bilibili] 投屏 %s：aid=%d，cid=%d，时长=%d，bizSessionId=%s", video, p.aid, p.cid, part.Duration, p.id)
	c.receive()
	c.mu.Lock()
	c.active = p
	extra := map[string]any{"oid": p.aid, "quality": c.quality, "danmaku_switch": c.danmaku}
	c.mu.Unlock()

	err = c.send(ctx, cmdPlay, p, 0, extra)

	c.mu.Lock()
	defer c.mu.Unlock()
	// 等待响应期间可能已经换歌，不改动新的投屏。
	if c.active == p {
		if err != nil {
			c.active = nil
		} else {
			p.correct(func(t *cast.Timeline) { t.Confirm(part.Duration) })
		}
	}
	return err
}

func (c *caster) Resume(ctx context.Context) error {
	return c.transport(ctx, cmdResume, nil, new(true))
}

func (c *caster) Pause(ctx context.Context) error {
	return c.transport(ctx, cmdPause, nil, new(false))
}

func (c *caster) Stop(ctx context.Context) error { return c.control(ctx, cmdStop, 0, nil) }

func (c *caster) Seek(ctx context.Context, seconds int) error {
	return c.transport(ctx, cmdSeek, &seconds, nil)
}

// transport 发出命令前先改本地状态，界面不等设备响应；命令失败时恢复，之后以设备回传为准。
// 调用方保证这类命令依次执行。
func (c *caster) transport(ctx context.Context, cmd command, position *int, playing *bool) error {
	seek := 0
	if position != nil {
		seek = *position
	}
	c.mu.Lock()
	p := c.active
	if p == nil {
		c.mu.Unlock()
		return c.send(ctx, cmd, nil, seek, nil)
	}
	fallback := new(p.timeline)
	p.fallback = fallback
	p.timeline.Update(position, playing)
	c.mu.Unlock()

	err := c.send(ctx, cmd, p, seek, nil)

	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		p.timeline = *fallback
	}
	p.fallback = nil
	return err
}

func (c *caster) Snapshot() (cast.Snapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		return cast.Snapshot{}, false
	}
	return c.active.timeline.Snapshot()
}

// SetVolume 接口只能按固定步长调节，没有绝对音量。
func (c *caster) SetVolume(context.Context, int) error { return cast.ErrUnsupported }

func (c *caster) Volume(context.Context) (int, bool, error) { return 0, false, nil }

func (c *caster) ChangeVolume(ctx context.Context, delta int) error {
	if delta > 0 {
		return c.control(ctx, cmdVolumeUp, 0, nil)
	}
	return c.control(ctx, cmdVolumeDown, 0, nil)
}

func (c *caster) SetDanmaku(ctx context.Context, on bool) error {
	if err := c.control(ctx, cmdDanmaku, 0, map[string]any{"danmaku_switch": on}); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.danmaku = on
	return nil
}

func (c *caster) Danmaku() (on, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.danmaku, true
}

func (c *caster) SetQuality(ctx context.Context, quality model.Quality) error {
	extra := map[string]any{"qn": map[string]any{"currentQn": map[string]any{"quality": quality}, "userDesireQn": 0}}
	if err := c.control(ctx, cmdQuality, 0, extra); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.quality = quality
	return nil
}

func (c *caster) Quality() (model.Quality, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.quality, true
}

// control 向当前投屏发送命令。
func (c *caster) control(ctx context.Context, cmd command, seek int, extra map[string]any) error {
	c.mu.Lock()
	p := c.active
	c.mu.Unlock()
	return c.send(ctx, cmd, p, seek, extra)
}

// send 发送命令并检查业务响应，p 为 nil 表示还没有投过歌曲。
func (c *caster) send(ctx context.Context, cmd command, p *playback, seek int, extra map[string]any) error {
	form := c.form(cmd, p, seek, extra)
	what := fmt.Sprintf("[Bilibili] %s：command=%d，设备=%s，端点=%s", commandNames[cmd], cmd, c.device, commandEndpoint)
	logger.Infof("%s，seek_ts=%d，参数=%v", what, seek, extra)
	status := ""
	fail := func(stage string, err error) error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		err = fmt.Errorf("%s失败：步骤=%s%s，错误=%w", what, stage, status, err)
		logger.Warnf("%v", err)
		return err
	}

	post := func(ctx context.Context) (*http.Response, error) {
		req, err := bilibili.NewTVRequest(ctx, commandEndpoint, form)
		if err != nil {
			return nil, err
		}
		resp, err := bilibili.Client.Do(req)
		return resp, upstream.StripURL(err)
	}
	var resp *http.Response
	var err error
	if cmd == cmdPlay {
		resp, err = cast.RetryRequest(ctx, what, post)
	} else {
		resp, err = post(ctx)
	}
	if err != nil {
		return fail("发送请求", err)
	}
	defer resp.Body.Close()
	status = fmt.Sprintf("，HTTP=%d", resp.StatusCode)
	body, err := upstream.ReadBody(resp.Body, maxReplyBytes)
	if err != nil {
		return fail("读取响应", err)
	}
	var r reply
	if err := json.Unmarshal(body, &r); err != nil {
		return fail("解析JSON响应", err)
	}
	if r.Code == nil || *r.Code != 0 {
		code := "null"
		if r.Code != nil {
			code = strconv.FormatInt(*r.Code, 10)
		}
		return fail("接口业务响应", fmt.Errorf("业务错误=%s，说明=%s", code, r.text("未提供说明")))
	}
	return nil
}

func (c *caster) form(cmd command, p *playback, seek int, extra map[string]any) string {
	device := map[string]any{
		"ott_buvid": c.device, "ott_mid": c.mid, "ott_build": 108500, "ott_mobi_app": "android_tv_yst",
	}
	full := map[string]any{
		"accessKey": c.token, "buvid": c.sender, "autoNext": true, "biz_id": 0, "oid": 0,
		"userDesireSpeed": json.Number("1.0"), "type": 0, "userVipInfo": 1,
	}
	params := url.Values{
		"access_key": {c.token},
		"appkey":     {bilibili.AppKey},
		"command":    {strconv.FormatInt(int64(cmd), 10)},
		"ott_buvid":  {c.device},
		"ts":         {strconv.FormatInt(time.Now().Unix(), 10)},
		"seek_ts":    {strconv.Itoa(seek)},
		"video_type": {"0"},
		"room_id":    {"0"},
		"mobi_app":   {"android"},
		"platform":   {"android"},
		"s_locale":   {"zh-Hans_CN"},
	}
	if p != nil {
		full["bizSessionId"] = p.id
		params.Set("aid", strconv.FormatUint(p.aid, 10))
		params.Set("cid", strconv.FormatUint(p.cid, 10))
	}
	maps.Copy(full, extra)
	params.Set("device_info", encodeJSON(device))
	params.Set("extra", encodeJSON(full))
	return bilibili.Encode(params)
}

func encodeJSON(value map[string]any) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err) // 只含字符串、数字和布尔值
	}
	return string(data)
}
