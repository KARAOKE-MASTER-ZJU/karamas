package engine

import (
	"testing"

	"karamas/core/cast"
	"karamas/core/model"
	"karamas/core/settings"
)

type choiceCaster struct {
	*fakeCaster
	choice model.Choice
}

func (c choiceCaster) Quality() (model.Quality, bool) { return c.choice.Quality, true }
func (c choiceCaster) Format() (model.Format, bool)   { return c.choice.Format, true }

// 页面只声明清晰度，起播后才知道实际取源方式，遥控标出的必须是实际值。
func TestRemoteMarksActualFormat(t *testing.T) {
	dlna := settings.NewDLNA()
	dlna.SetHLS(true)
	caster := choiceCaster{newFake(true), model.Choice{Quality: model.P720, Format: model.HLS}}
	e := &Engine{caster: caster, settings: dlna}
	quality, format := caster.choice.Quality, caster.choice.Format
	options := qualityOptions(e, []model.MediaQuality{
		{QN: 64, Label: "720P", Formats: []model.Format{model.TS, model.HLS}},
	}, State{Quality: &quality, Format: &format, Capabilities: cast.Capabilities{}})
	var current []any
	for _, option := range options {
		if option["now"] == true {
			current = append(current, option["format"])
		}
	}
	if len(options) != 2 || len(current) != 1 || current[0] != model.HLS {
		t.Fatalf("选项为 %v", options)
	}
}
