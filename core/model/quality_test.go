package model

import (
	"slices"
	"strings"
	"testing"
)

func TestOfferedFormatsIntersectSourceAndMode(t *testing.T) {
	items := []MediaQuality{
		{QN: 80, Label: "1080P", Formats: []Format{HLS, DASH, MP4}},
		{QN: 64, Label: "720P", Formats: []Format{TS, HLS}},
	}
	for _, c := range []struct {
		mode       Mode
		split, vod []Format
	}{
		{LocalMode(), []Format{MP4, DASH, HLS}, []Format{HLS}},
		{ProxyMode(false), []Format{MP4, DASH}, []Format{TS}},
		{ProxyMode(true), []Format{MP4, DASH, HLS}, []Format{TS, HLS}},
		{DirectMode(false), []Format{MP4}, nil},
		{DirectMode(true), []Format{MP4, HLS}, []Format{HLS}},
	} {
		choices, err := AvailableQualities(items, c.mode, 0)
		if err != nil {
			t.Fatal(err)
		}
		formats := func(qn uint32) []Format {
			for _, item := range choices {
				if item.QN == qn {
					return item.Formats
				}
			}
			return nil
		}
		if got := formats(80); !slices.Equal(got, c.split) {
			t.Errorf("%+v 分轨源：%v，应为 %v", c.mode, got, c.split)
		}
		if got := formats(64); !slices.Equal(got, c.vod) {
			t.Errorf("%+v 点播源：%v，应为 %v", c.mode, got, c.vod)
		}
	}
}

func TestDirectWithoutHLSExplainsWhyAPlaylistCannotPlay(t *testing.T) {
	_, err := AvailableQualities([]MediaQuality{{QN: 64, Formats: []Format{TS, HLS}}}, DirectMode(false), 0)
	if err == nil || !strings.Contains(err.Error(), "反向代理") || !strings.Contains(err.Error(), "HLS") {
		t.Fatalf("提示不完整：%v", err)
	}
}

func TestUnavailablePreferenceFallsBackInModeOrder(t *testing.T) {
	for _, c := range []struct {
		preferred Format
		available []Format
		want      Format
	}{
		{TS, []Format{HLS, DASH, MP4}, MP4},
		{MP4, []Format{HLS, DASH}, DASH},
		{MP4, []Format{HLS, TS}, TS},
		{HLS, []Format{TS, HLS}, HLS},
		{TS, nil, ""},
	} {
		var available []Choice
		for _, f := range c.available {
			available = append(available, Choice{P720, f})
		}
		if got, _ := SelectChoice(Choice{P720, c.preferred}, available); got.Format != c.want {
			t.Errorf("%s 从 %v 选出 %q，应为 %q", c.preferred, c.available, got.Format, c.want)
		}
	}
}

func TestQualityPrefersTheHighestNotAboveTheTarget(t *testing.T) {
	pick := func(target Quality, available ...Quality) Quality {
		var choices []Choice
		for _, q := range available {
			choices = append(choices, Choice{q, DASH})
		}
		got, _ := SelectChoice(Choice{target, DASH}, choices)
		return got.Quality
	}
	if got := pick(P1080, P360, P720, P4K); got != P720 {
		t.Errorf("应选不高于目标的最高档，得到 %d", got)
	}
	if got := pick(P360, P1080, P720); got != P720 {
		t.Errorf("只有更高档时应选最低档，得到 %d", got)
	}
}
