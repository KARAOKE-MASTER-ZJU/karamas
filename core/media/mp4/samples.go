package mp4

import (
	"math"

	"karamas/core/upstream"
)

// maxSamples 样本索引的内存上限。
const maxSamples = 1_000_000

// sample 分片中一个样本的位置和时间。
type sample struct {
	offset      int64
	size        uint32
	duration    uint32
	composition int32
	sync        bool
	decodeTime  uint64
}

func (s sample) end() int64 { return s.offset + int64(s.size) }

// sampleDefaults trex 给出的默认时长、大小和标志。
type sampleDefaults [3]uint32

func trackDefaults(moov box, trackID uint32) (sampleDefaults, error) {
	var defaults sampleDefaults
	mvex, err := child(moov, "mvex")
	if err != nil {
		return defaults, err
	}
	trexes, err := childrenOf(mvex, "trex")
	if err != nil {
		return defaults, err
	}
	for _, trex := range trexes {
		r := reader{data: trex.body()}
		r.full()
		if r.u32() != trackID {
			continue
		}
		if r.u32() != 1 && r.err == nil {
			return defaults, upstream.Invalid("不支持多个样本描述")
		}
		for i := range defaults {
			defaults[i] = r.u32()
		}
		return defaults, r.err
	}
	return defaults, upstream.Invalid("MP4 缺少分片默认参数")
}

// fragmentTrackID 返回 traf 所属的轨道。
func fragmentTrackID(traf box) (uint32, error) {
	tfhd, err := child(traf, "tfhd")
	if err != nil {
		return 0, err
	}
	r := reader{data: tfhd.body()}
	r.full()
	id := r.u32()
	return id, r.err
}

// fragmentSamples 解析一个 traf 的样本。偏移为源文件中的绝对位置；时间轴是否连续由调用方校验。
func fragmentSamples(traf box, moofOffset int64, defaults sampleDefaults) ([]sample, error) {
	tfhd, err := child(traf, "tfhd")
	if err != nil {
		return nil, err
	}
	r := reader{data: tfhd.body()}
	_, flags := r.full()
	r.u32() // track_ID
	base := moofOffset
	if flags&1 != 0 {
		if base = int64(r.u64()); base < 0 {
			return nil, upstream.Invalid("样本偏移无效")
		}
	} else if flags&0x020000 == 0 {
		// 后续 traf 的隐含基准是前一个 traf 的数据末尾，直接拒绝，避免用错位置。
		return nil, upstream.Invalid("分片没有给出数据的起始位置")
	}
	if flags&2 != 0 && r.u32() != 1 {
		return nil, upstream.Invalid("不支持多个样本描述")
	}
	for i, flag := range []uint32{8, 16, 32} {
		if flags&flag != 0 {
			defaults[i] = r.u32()
		}
	}
	if r.err != nil {
		return nil, r.err
	}
	decodeTime, err := fragmentDecodeTime(traf)
	if err != nil {
		return nil, err
	}
	truns, err := childrenOf(traf, "trun")
	if err != nil {
		return nil, err
	}
	var samples []sample
	cursor := int64(-1)
	for _, trun := range truns {
		r := reader{data: trun.body()}
		version, flags := r.full()
		count := int(r.u32())
		if version > 1 {
			return nil, upstream.Invalid("不支持的 trun 版本")
		}
		if len(samples)+count > maxSamples {
			return nil, upstream.Invalid("样本数量超出上限")
		}
		if flags&1 != 0 {
			if cursor = base + int64(int32(r.u32())); cursor < 0 {
				return nil, upstream.Invalid("样本偏移无效")
			}
		} else if cursor < 0 {
			return nil, upstream.Invalid("分片没有给出样本偏移")
		}
		values := defaults
		if flags&4 != 0 {
			if flags&0x400 != 0 {
				return nil, upstream.Invalid("样本标志重复")
			}
			values[2] = r.u32()
		}
		for range count {
			for i, flag := range []uint32{0x100, 0x200, 0x400} {
				if flags&flag != 0 {
					values[i] = r.u32()
				}
			}
			s := sample{offset: cursor, duration: values[0], size: values[1], sync: values[2]&0x10000 == 0, decodeTime: decodeTime}
			if flags&0x800 != 0 {
				s.composition = int32(r.u32())
				if version == 0 && s.composition < 0 {
					return nil, upstream.Invalid("样本显示时间偏移溢出")
				}
			}
			if r.err != nil {
				return nil, r.err
			}
			if s.duration == 0 || s.size == 0 {
				return nil, upstream.Invalid("样本时长或大小为零")
			}
			if cursor > math.MaxInt64-int64(s.size) || decodeTime > math.MaxUint64-uint64(s.duration) {
				return nil, upstream.Invalid("样本偏移或时间溢出")
			}
			samples = append(samples, s)
			cursor += int64(s.size)
			decodeTime += uint64(s.duration)
			values[2] = defaults[2] // first_sample_flags 只用于第一个样本
		}
		if r.err != nil {
			return nil, r.err
		}
	}
	if len(samples) == 0 {
		return nil, upstream.Invalid("分片没有样本")
	}
	return samples, nil
}

func fragmentDecodeTime(traf box) (uint64, error) {
	tfdt, err := child(traf, "tfdt")
	if err != nil {
		return 0, err
	}
	r := reader{data: tfdt.body()}
	version, _ := r.full()
	if version > 1 {
		return 0, upstream.Invalid("不支持的 tfdt 版本")
	}
	t := r.sized(version)
	return t, r.err
}
