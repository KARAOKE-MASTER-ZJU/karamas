package main

import (
	"context"

	"karamas/app/src-mygo/android"
)

func listDisplays(ctx context.Context) ([]playbackDisplay, error) {
	displays, err := android.Displays(ctx)
	if err != nil {
		return nil, failure("DISPLAY_DISCOVERY", err.Error())
	}
	list := make([]playbackDisplay, len(displays))
	for i, d := range displays {
		list[i] = playbackDisplay{ID: d.ID, Name: d.Name, Width: d.Width, Height: d.Height}
	}
	return list, nil
}

func identifyDisplays(ctx context.Context, ids []string) error {
	return withCode("ANDROID_PRESENTATION", android.IdentifyDisplays(ctx, ids))
}
