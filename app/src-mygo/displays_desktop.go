//go:build !android && !ios

package main

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"slices"
	"time"

	"github.com/egoist/mygo"
)

const (
	identifierSize     = 160
	identifierMargin   = 24
	identifierDuration = 3 * time.Second
)

// displayID 包含位置：重新排列屏幕后，旧列表里的选择应提示刷新。
func displayID(d mygo.Display) string {
	return fmt.Sprintf("screen:%d:%d:%d", d.ID, d.Bounds.X, d.Bounds.Y)
}

func displayByID(id string) (mygo.Display, bool) {
	displays := mygo.Screen.Displays()
	i := slices.IndexFunc(displays, func(d mygo.Display) bool { return displayID(d) == id })
	if i < 0 {
		return mygo.Display{}, false
	}
	return displays[i], true
}

func listDisplays(context.Context) ([]playbackDisplay, error) {
	displays := mygo.Screen.Displays()
	list := make([]playbackDisplay, len(displays))
	for i, d := range displays {
		pixels := func(size int) int { return int(math.Round(float64(size) * d.ScaleFactor)) }
		list[i] = playbackDisplay{
			ID: displayID(d), Name: d.Label, Width: pixels(d.Bounds.Width), Height: pixels(d.Bounds.Height),
		}
		if runtime.GOOS != "linux" {
			list[i].BuiltIn = &d.Internal
		}
	}
	return list, nil
}

// identifyDisplays 在每块屏幕的左上角显示编号，ids 须与当前屏幕一致。
func identifyDisplays(_ context.Context, ids []string) error {
	displays := mygo.Screen.Displays()
	current := make([]string, len(displays))
	for i, d := range displays {
		current[i] = displayID(d)
	}
	if len(ids) == 0 || !slices.Equal(ids, current) {
		return failure("DISPLAY_UNAVAILABLE", "屏幕已变化，请刷新屏幕列表后重试。")
	}
	for i, d := range displays {
		w := mygo.NewWindow(mygo.WindowOptions{
			Title: fmt.Sprintf("屏幕 %d", i+1), URL: fmt.Sprintf("/screen-identifier.html?number=%d", i+1),
			Position: &mygo.Point{
				X: d.WorkArea.X + min(identifierMargin, max(d.WorkArea.Width-identifierSize, 0)),
				Y: d.WorkArea.Y + min(identifierMargin, max(d.WorkArea.Height-identifierSize, 0)),
			},
			Width: identifierSize, Height: identifierSize,
			Hidden: true, Frameless: true, AlwaysOnTop: true, SkipTaskbar: true, IgnoreMouseEvents: true,
			DisableResize: true, DisableMinimize: true, DisableMaximize: true, DisableClose: true,
			DisableFocus: true, DisableShadow: true, BackgroundColor: "#1b1c20",
		})
		w.SetVisibleOnAllWorkspaces(true)
		w.OnReadyToShow(w.ShowInactive)
		defer w.Destroy()
	}
	time.Sleep(identifierDuration)
	return nil
}
