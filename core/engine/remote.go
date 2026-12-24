package engine

import (
	"context"
	"encoding/json"
	"math"
	"runtime"
	"strings"
	"time"

	"karamas/core/bilibili"
	"karamas/core/cast"
	"karamas/core/model"
	"karamas/core/playlist"
	"karamas/core/sources"
)

// remoteHeartbeat 无变化时的完整上报间隔，覆盖设备侧变化等没有事件来源的情况。
const remoteHeartbeat = 5 * time.Second

// Client 宿主传入的客户端标识；名字由用户在设置里决定。
type Client struct {
	Enabled bool
	AppID   string
	Name    string
}

// DefaultClientName 未设置设备名称时上报的名字。
func DefaultClientName() string {
	label, ok := map[string]string{
		"android": "Android", "ios": "iOS", "darwin": "macOS", "windows": "Windows", "linux": "Linux",
	}[runtime.GOOS]
	if !ok {
		label = "设备"
	}
	return label + " 投屏"
}

// registration 生成每次建连后发送的注册帧。
func registration(client Client, mode cast.Kind, target string) []byte {
	// 名字只用于展示：留空回退到平台名，超出协议上限就截断。
	name := strings.TrimSpace(client.Name)
	if name == "" {
		name = DefaultClientName()
	} else if runes := []rune(name); len(runes) > 80 {
		name = string(runes[:80])
	}
	return encode(map[string]any{
		"v":      1,
		"type":   "remote:register",
		"appId":  client.AppID,
		"name":   name,
		"target": map[string]any{"name": target, "mode": mode},
	})
}

func encode(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err) // 只编码本包构造的值
	}
	return data
}

func (e *Engine) runRemoteCommands() {
	for {
		select {
		case <-e.ctx.Done():
			return
		case command := <-e.remote.Commands():
			// 停用或重连前排队的命令不再执行。
			if e.remote.Accepts(command.SessionID) {
				e.execute(command)
			}
		}
	}
}

func (e *Engine) execute(c playlist.RemoteCommand) {
	var err error
	number := func(key string) (float64, bool) {
		value, ok := c.Payload[key].(float64)
		return value, ok && !math.IsNaN(value) && value >= 0
	}
	switch c.Command {
	case "play", "pause":
		_, err = e.SetPlaying(e.ctx, c.Command == "play")
	case "seek":
		seconds, ok := number("seconds")
		if !ok {
			logger.Warnf("遥控 seek 缺少秒数")
			return
		}
		err = e.Seek(e.ctx, int(min(seconds, math.MaxInt32)))
	case "setVolume":
		volume, ok := number("volume")
		if !ok {
			logger.Warnf("遥控 setVolume 缺少音量")
			return
		}
		_, err = e.SetVolume(e.ctx, int(min(volume, 100)))
	case "changeVolume":
		increase, ok := c.Payload["increase"].(bool)
		if !ok {
			logger.Warnf("遥控 changeVolume 缺少方向")
			return
		}
		delta := 5
		if !increase {
			delta = -delta
		}
		err = e.ChangeVolume(e.ctx, delta)
	case "setAudioDelay":
		milliseconds, ok := c.Payload["milliseconds"].(float64)
		if !ok {
			logger.Warnf("遥控 setAudioDelay 缺少毫秒数")
			return
		}
		_, err = e.SetAudioDelay(e.ctx, int(milliseconds))
	case "setDanmaku":
		enabled, ok := c.Payload["enabled"].(bool)
		if !ok {
			logger.Warnf("遥控 setDanmaku 缺少开关状态")
			return
		}
		_, err = e.SetDanmaku(e.ctx, enabled)
	case "setQuality":
		qn, ok := number("qn")
		quality, valid := model.QualityFromQN(uint32(min(qn, math.MaxInt32)))
		if !ok || !valid {
			logger.Warnf("遥控 setQuality 的清晰度无效")
			return
		}
		if name, ok := c.Payload["format"].(string); ok {
			format, valid := model.ParseFormat(name)
			if !valid {
				logger.Warnf("遥控 setQuality 的取源方式无效")
				return
			}
			_, err = e.SetChoice(e.ctx, model.Choice{Quality: quality, Format: format})
		} else {
			err = e.SetQuality(e.ctx, quality)
		}
	case "recast":
		// 重投可能持续很久，不阻塞后续命令。
		go func() {
			if _, err := e.Recast(); err != nil {
				logger.Warnf("遥控重新投屏失败：%v", err)
			}
		}()
	default:
		logger.Debugf("忽略未知遥控命令: %s", c.Command)
	}
	if err != nil {
		logger.Warnf("遥控命令 %s 执行失败: %v", c.Command, err)
	}
}

// reportRemote 在遥控注册期间上报播放状态。
func (e *Engine) reportRemote() {
	reporter := remoteReporter{engine: e}
	for {
		status, changed := e.remote.Status()
		if status.Phase == playlist.RemoteRegistered {
			ctx, cancel := context.WithCancel(e.ctx)
			go func() {
				select {
				case <-changed:
					cancel()
				case <-ctx.Done():
				}
			}()
			reporter.run(ctx, status.SessionID)
			cancel()
		}
		select {
		case <-e.ctx.Done():
			return
		case <-changed:
		}
	}
}

// remoteReporter 生成播放状态帧，清晰度按歌曲缓存，切歌时才重新查询。
type remoteReporter struct {
	engine *Engine
	seq    uint64
	song   string
	items  []model.MediaQuality
}

func (r *remoteReporter) run(ctx context.Context, sessionID string) {
	// 首帧只读取已有状态，清晰度查询随后补齐。
	r.publish(sessionID)
	heartbeat := time.NewTicker(remoteHeartbeat)
	defer heartbeat.Stop()
	for {
		r.refresh(ctx)
		if ctx.Err() != nil {
			return
		}
		r.publish(sessionID)
		select {
		case <-ctx.Done():
			return
		case <-r.engine.wake:
		case <-heartbeat.C:
		}
	}
}

func (r *remoteReporter) publish(sessionID string) {
	r.seq++
	r.engine.remote.Publish(sessionID, encode(r.frame(r.engine.State())))
}

func (r *remoteReporter) refresh(ctx context.Context) {
	state := r.engine.State()
	song := ""
	if state.Song != nil && !state.Live {
		song = state.Song.URL
	}
	if song == r.song {
		return
	}
	var items []model.MediaQuality
	var err error
	switch {
	case song == "":
	case r.engine.caster.Kind() == cast.Bilibili:
		items, err = bilibili.MediaQualities(ctx, song)
	default:
		items, err = sources.Qualities(ctx, song)
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		logger.Debugf("查询遥控清晰度失败: %v", err)
	}
	r.song, r.items = song, items
}

func (r *remoteReporter) frame(state State) map[string]any {
	qualities := []map[string]any{}
	if state.Song != nil && state.Song.URL == r.song && !state.Live {
		qualities = qualityOptions(r.engine, r.items, state)
	}
	capabilities := map[string]any{
		"absoluteVolume": state.Capabilities.AbsoluteVolume,
		"seek":           state.Capabilities.Seek,
		"quality":        len(qualities) > 0,
	}
	// 当前设备、连接方式或配置不支持的能力不上报，网页不显示对应控件；false 只表示当前歌曲不支持。
	var audioDelay *int
	if mode, ok := r.engine.mode(); ok && !mode.Direct() {
		audioDelay = state.AudioDelay
		capabilities["audioDelay"] = audioDelay != nil
	}
	if state.Danmaku != nil {
		capabilities["danmaku"] = true
	}
	unknown := func(value int) *int { return optional(value, value >= 0) }
	return map[string]any{
		"v":    1,
		"type": "remote:playback",
		"playback": map[string]any{
			"seq":          r.seq,
			"position":     unknown(state.Current),
			"duration":     unknown(state.Total),
			"volume":       unknown(state.Volume),
			"isPlaying":    state.Playing,
			"audioDelay":   audioDelay,
			"danmaku":      state.Danmaku,
			"qualities":    qualities,
			"capabilities": capabilities,
		},
	}
}

func qualityOptions(e *Engine, items []model.MediaQuality, state State) []map[string]any {
	options := []map[string]any{}
	add := func(item model.MediaQuality, format model.Format) {
		option := map[string]any{"qn": item.QN, "label": item.Label}
		current := state.Quality != nil && uint32(*state.Quality) == item.QN
		if format != "" {
			option["format"] = format
			current = current && state.Format != nil && *state.Format == format
		}
		if current {
			option["now"] = true
		}
		options = append(options, option)
	}
	mode, ok := e.mode()
	if !ok {
		// 小电视只接受 qn，不提供取源方式。
		for _, item := range items {
			add(item, "")
		}
		return options
	}
	available, _ := model.AvailableQualities(items, mode, e.currentQN())
	for _, format := range mode.Formats() {
		for _, item := range available {
			for _, supported := range item.Formats {
				if supported == format {
					add(item, format)
				}
			}
		}
	}
	return options
}
