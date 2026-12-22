package main

import (
	"context"

	"karamas/app/src-mygo/output"
)

// GetPlaybackOutputCapabilities 返回当前平台支持的播放位置。
func (a *App) GetPlaybackOutputCapabilities() output.Capabilities { return a.output.Capabilities() }

// GetPlaybackOutput 返回当前播放位置。
func (a *App) GetPlaybackOutput() output.View { return a.output.Current() }

// SetPlaybackOutput 切换播放位置：embedded、window 或屏幕列表中的标识。
func (a *App) SetPlaybackOutput(ctx context.Context, args struct {
	Output string `json:"output"`
}) error {
	// 返回内嵌时发起调用的控制窗口会关闭，切换仍要执行完。
	return withCode("PLAYBACK_WINDOW", a.output.Set(context.WithoutCancel(ctx), args.Output))
}

// FocusPlaybackOutput 把播放窗口带到最前。
func (a *App) FocusPlaybackOutput() { a.output.Focus() }

// PlaybackOutputReady 播放文档已切到纯视频布局。
func (a *App) PlaybackOutputReady(args struct {
	RequestID uint64 `json:"requestId"`
}) {
	a.output.Ready(args.RequestID)
}

// PlaybackControllerReady 控制界面已可显示。
func (a *App) PlaybackControllerReady() { a.output.ControllerReady() }

// ListPlaybackDisplays 枚举可用屏幕。
func (a *App) ListPlaybackDisplays(ctx context.Context) ([]output.Display, error) {
	displays, err := output.Displays(ctx)
	return displays, withCode("DISPLAY_DISCOVERY", err)
}

// IdentifyPlaybackDisplays 在每块屏幕上短暂显示编号。
func (a *App) IdentifyPlaybackDisplays(ctx context.Context, args struct {
	DisplayIDs []string `json:"displayIds"`
}) error {
	return withCode("DISPLAY_IDENTIFY", output.Identify(ctx, args.DisplayIDs))
}
