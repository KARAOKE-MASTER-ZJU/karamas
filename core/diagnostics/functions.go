package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"karamas/core/cast/dlna"
	"karamas/core/model"
)

const (
	stateTimeout  = 15 * time.Second
	stateInterval = 250 * time.Millisecond
	undeclared    = "设备未提供此服务"
)

// step 一项功能，标题用于显示。
type step struct{ title, service, action string }

// transport AVTransport 服务的一项功能。
func transport(title, action string) step { return step{title, "AVTransport", action} }

// runner 逐项测试并报告进展。
type runner struct {
	tester   *Tester
	services []Service
	report   func(FunctionCheck)
}

func (r *runner) publish(s step, state State, detail string, response *Response) {
	r.report(FunctionCheck{Title: s.title, Service: s.service, Action: s.action, State: state, Detail: detail, Response: response})
}

// record 报告一次请求的结果，设备接受时 ok 为 true。
func (r *runner) record(s step, response *Response) (fields map[string]string, ok bool) {
	if response.succeeded() {
		r.publish(s, Passed, "", response)
		return response.Fields, true
	}
	detail := response.Fields["errorDescription"]
	if response.Error != nil {
		detail = *response.Error
	} else if detail == "" && response.Status != nil {
		detail = fmt.Sprintf("HTTP %d", *response.Status)
	}
	r.publish(s, Failed, detail, response)
	return nil, false
}

// call 直接调用一项动作。
func (r *runner) call(ctx context.Context, s step, args ...string) (map[string]string, bool) {
	service := findService(r.services, s.service)
	if service == nil {
		r.publish(s, Undeclared, undeclared, nil)
		return nil, false
	}
	r.publish(s, Running, "", nil)
	response, err := service.soap(ctx, s.action, args...)
	if err != nil {
		r.publish(s, Failed, err.Error(), nil)
		return nil, false
	}
	return r.record(s, response)
}

// control 执行一次播放控制测试。
func (r *runner) control(ctx context.Context, s step, test PlaybackTest) bool {
	if findService(r.services, s.service) == nil {
		r.publish(s, Undeclared, undeclared, nil)
		return false
	}
	r.publish(s, Running, "", nil)
	responses, err := r.tester.Execute(ctx, test)
	if err != nil {
		r.publish(s, Failed, err.Error(), nil)
		return false
	}
	_, ok := r.record(s, &responses[0])
	return ok
}

// wait 反复查询，直到 evaluate 认为满足条件；detail 说明当前状态，err 表示响应无法使用。
func (r *runner) wait(ctx context.Context, s step, evaluate func(fields map[string]string) (done bool, detail string, err error)) bool {
	service := findService(r.services, s.service)
	deadline := time.Now().Add(stateTimeout)
	for {
		response, err := service.soap(ctx, s.action, "InstanceID", "0")
		if err != nil {
			r.publish(s, Failed, err.Error(), nil)
			return false
		}
		if !response.succeeded() {
			r.record(s, response)
			return false
		}
		done, detail, err := evaluate(response.Fields)
		switch {
		case err != nil:
			r.publish(s, Failed, err.Error(), response)
			return false
		case done:
			r.record(s, response)
			return true
		case !time.Now().Before(deadline):
			r.publish(s, Failed, detail+"，等待超时", response)
			return false
		}
		r.publish(s, Running, detail, response)
		select {
		case <-ctx.Done():
		case <-time.After(stateInterval):
		}
	}
}

func (r *runner) waitState(ctx context.Context, title, expected string) bool {
	return r.wait(ctx, transport(title, "GetTransportInfo"), func(fields map[string]string) (bool, string, error) {
		current, ok := fields["CurrentTransportState"]
		if !ok {
			return false, "", errors.New("未返回 CurrentTransportState")
		}
		current = strings.TrimSpace(current)
		return current == expected, fmt.Sprintf("当前 %s，等待 %s", current, expected), nil
	})
}

func (r *runner) waitProgress(ctx context.Context) bool {
	previous := -1
	return r.wait(ctx, transport("播放进度确认", "GetPositionInfo"), func(fields map[string]string) (bool, string, error) {
		current, ok := fields["RelTime"]
		if !ok {
			return false, "", errors.New("未返回 RelTime")
		}
		seconds, ok := dlna.ParseTime(current)
		if !ok {
			return false, "", fmt.Errorf("无效的 RelTime：%s", current)
		}
		advanced := previous >= 0 && seconds > previous
		previous = seconds
		return advanced, fmt.Sprintf("当前进度 %s，等待进度推进", current), nil
	})
}

// TestFunctions 依次测试设备的各项功能，每次状态变化调用 onCheck。提前取消时仍会停止播放。
func (t *Tester) TestFunctions(ctx context.Context, songURL string, onCheck func(FunctionCheck)) error {
	info, err := DescribeDevice(ctx, t.Location)
	if err != nil {
		return err
	}
	r := &runner{tester: t, services: info.Services, report: onCheck}
	if _, ok := r.record(step{"设备信息", "Device", "description"}, &info.Response); !ok {
		return nil
	}
	r.call(ctx, step{"媒体协议", "ConnectionManager", "GetProtocolInfo"})
	for _, s := range []step{
		transport("播放状态", "GetTransportInfo"),
		transport("媒体信息", "GetMediaInfo"),
		transport("设备能力", "GetDeviceCapabilities"),
		transport("播放设置", "GetTransportSettings"),
		transport("可用动作", "GetCurrentTransportActions"),
	} {
		r.call(ctx, s, "InstanceID", "0")
	}
	r.controls(ctx, r.play(ctx, songURL))
	r.levels(ctx)
	if r.control(context.WithoutCancel(ctx), transport("停止", "Stop"), PlaybackTest{Action: "stop"}) && ctx.Err() == nil {
		r.waitState(ctx, "停止状态确认", "STOPPED")
	}
	return context.Cause(ctx)
}

// play 加载测试媒体并确认开始播放。
func (r *runner) play(ctx context.Context, songURL string) bool {
	stop, load, play := transport("播放前停止", "Stop"), transport("设置媒体", "SetAVTransportURI"), transport("播放", "Play")
	if findService(r.services, load.service) == nil {
		r.publish(load, Undeclared, undeclared, nil)
		r.publish(play, Undeclared, undeclared, nil)
		return false
	}
	r.publish(load, Running, "", nil)
	responses, err := r.tester.Execute(ctx, PlaybackTest{Action: "load", SongURL: songURL, Format: model.MP4})
	if err != nil {
		r.publish(load, Failed, err.Error(), nil)
		r.publish(play, Skipped, "测试媒体未就绪", nil)
		return false
	}
	played := false
	for i, s := range []step{stop, load, play}[:len(responses)] {
		_, played = r.record(s, &responses[i])
	}
	if len(responses) < 3 {
		r.publish(play, Skipped, "设置媒体未成功", nil)
		return false
	}
	return played && r.waitState(ctx, "播放状态确认", "PLAYING") && r.waitProgress(ctx)
}

// controls 测试播放控制，ready 表示测试媒体正在播放。
func (r *runner) controls(ctx context.Context, ready bool) {
	for _, item := range []struct {
		step
		test PlaybackTest
		// confirm 设备接受后应进入的状态，为空时不确认。
		confirm, state string
	}{
		{transport("暂停", "Pause"), PlaybackTest{Action: "pause"}, "暂停状态确认", "PAUSED_PLAYBACK"},
		{transport("继续", "Play"), PlaybackTest{Action: "play"}, "继续状态确认", "PLAYING"},
		{transport("定位", "Seek"), PlaybackTest{Action: "seek"}, "", ""},
		{transport("读取进度", "GetPositionInfo"), PlaybackTest{Action: "read"}, "", ""},
	} {
		if !ready {
			r.publish(item.step, Skipped, "测试媒体未就绪", nil)
		} else if r.control(ctx, item.step, item.test) && item.state != "" {
			r.waitState(ctx, item.confirm, item.state)
		}
	}
}

// levels 读取音量和静音，再把原值写回，不改变设备的设置。
func (r *runner) levels(ctx context.Context) {
	for _, item := range []struct{ label, name string }{{"音量", "Volume"}, {"静音", "Mute"}} {
		set := step{"设置" + item.label, "RenderingControl", "Set" + item.name}
		fields, _ := r.call(ctx, step{"读取" + item.label, "RenderingControl", "Get" + item.name}, "InstanceID", "0", "Channel", "Master")
		if value, ok := fields["Current"+item.name]; ok {
			r.call(ctx, set, "InstanceID", "0", "Channel", "Master", "Desired"+item.name, value)
		} else {
			r.publish(set, Skipped, "未取得当前"+item.label, nil)
		}
	}
}
