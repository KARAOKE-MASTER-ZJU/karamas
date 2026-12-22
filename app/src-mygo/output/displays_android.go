package output

import (
	"context"

	"karamas/app/src-mygo/android"
)

// Displays 列出可用于播放的屏幕。
func Displays(ctx context.Context) ([]Display, error) {
	displays, err := android.Displays(ctx)
	if err != nil {
		return nil, err
	}
	list := make([]Display, len(displays))
	for i, d := range displays {
		list[i] = Display{ID: d.ID, Name: d.Name, Width: d.Width, Height: d.Height}
	}
	return list, nil
}

// Identify 在每块屏幕上短暂显示编号。
func Identify(ctx context.Context, ids []string) error {
	return android.IdentifyDisplays(ctx, ids)
}
