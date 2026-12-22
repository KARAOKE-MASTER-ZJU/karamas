package cast

import (
	"context"
	"errors"
	"slices"

	"karamas/core/model"
	"karamas/core/sources"
)

// RejectedError 播放端在加载或起播时拒绝了 Format 的媒体，可以换其他取源方式。
type RejectedError struct {
	Format model.Format
	Err    error
}

func (e *RejectedError) Error() string { return e.Err.Error() }
func (e *RejectedError) Unwrap() error { return e.Err }

// LoadWithFallback 以 mode 允许的取源方式调用 load。
// 播放端拒绝媒体后，只用这首歌提供的、还没被拒绝过的方式重试。
func LoadWithFallback(ctx context.Context, song string, mode model.Mode, load func(allowed []model.Format) error) error {
	allowed := slices.Clone(mode.Formats())
	for {
		err := load(allowed)
		rejected, ok := errors.AsType[*RejectedError](err)
		if !ok {
			return err
		}
		i := slices.Index(allowed, rejected.Format)
		if i < 0 || len(allowed) == 1 || ctx.Err() != nil {
			return rejected.Err
		}
		allowed = slices.Delete(allowed, i, i+1)
		qualities, queryErr := sources.Qualities(ctx, song)
		if queryErr != nil {
			return rejected.Err
		}
		allowed = slices.DeleteFunc(allowed, func(f model.Format) bool {
			return !slices.ContainsFunc(qualities, func(q model.MediaQuality) bool { return slices.Contains(q.Formats, f) })
		})
		if len(allowed) == 0 {
			return rejected.Err
		}
	}
}
