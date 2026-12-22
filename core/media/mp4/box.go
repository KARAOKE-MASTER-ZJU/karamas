// Package mp4 读取和改写 MP4：把 DASH 分轨映射成可定位的普通 MP4、调整音视频时间轴、解密 CENC 分片。
// 只处理元数据，不重新编码媒体。
package mp4

import (
	"encoding/binary"
	"math"
	"math/bits"

	"karamas/core/upstream"
)

var be = binary.BigEndian

// box 一个完整的 MP4 box，包含头部；由 parse 校验过边界。
type box []byte

func (b box) kind() string { return string(b[4:8]) }

func (b box) headerSize() int {
	if be.Uint32(b) == 1 {
		return 16
	}
	return 8
}

func (b box) body() []byte { return b[b.headerSize():] }

// parse 解析连续的 box，不假设外层还有容器头。大小为 0 的 box 延伸到末尾。
func parse(data []byte) ([]box, error) {
	var out []box
	for len(data) > 0 {
		size, header, err := boxSize(data)
		if err != nil {
			return nil, err
		}
		if size == 0 {
			size = int64(len(data))
		}
		if size < int64(header) || size > int64(len(data)) {
			return nil, upstream.Invalid("MP4 box 超出所在范围")
		}
		out = append(out, box(data[:size]))
		data = data[size:]
	}
	return out, nil
}

// boxSize 读取头部声明的大小和头部长度，大小为 0 表示延伸到末尾。
func boxSize(head []byte) (size int64, header int, err error) {
	if len(head) >= 8 {
		if n := be.Uint32(head); n != 1 {
			return int64(n), 8, nil
		}
		if len(head) >= 16 {
			if n := be.Uint64(head[8:]); n >= 16 && n <= math.MaxInt64 {
				return int64(n), 16, nil
			}
			return 0, 0, upstream.Invalid("MP4 box 大小无效")
		}
	}
	return 0, 0, upstream.Invalid("MP4 box 头部不完整")
}

// one 要求 data 正好是一个 box。
func one(data []byte) (box, error) {
	boxes, err := parse(data)
	if err != nil {
		return nil, err
	}
	if len(boxes) != 1 {
		return nil, upstream.Invalid("MP4 box 大小与内容不符")
	}
	return boxes[0], nil
}

// find 返回首个指定类型的 box，没有时为 nil。
func find(boxes []box, kind string) box {
	for _, b := range boxes {
		if b.kind() == kind {
			return b
		}
	}
	return nil
}

// child 逐级查找子 box，返回的切片与 b 共用内存。
func child(b box, path ...string) (box, error) {
	for _, kind := range path {
		children, err := parse(b.body())
		if err != nil {
			return nil, err
		}
		if b = find(children, kind); b == nil {
			return nil, upstream.Invalid("MP4 缺少 %s", kind)
		}
	}
	return b, nil
}

// childrenOf 返回指定类型的全部直接子 box。
func childrenOf(b box, kind string) ([]box, error) {
	children, err := parse(b.body())
	if err != nil {
		return nil, err
	}
	var out []box
	for _, c := range children {
		if c.kind() == kind {
			out = append(out, c)
		}
	}
	return out, nil
}

// offsetIn 返回 part 在 all 中的位置，part 必须是从 all 切出的。
func offsetIn(all, part []byte) int { return cap(all) - cap(part) }

// makeBox 封装一个 box。内容来自限定大小的元数据，不会超过 32 位长度。
func makeBox(kind string, parts ...[]byte) box {
	size := 8
	for _, p := range parts {
		size += len(p)
	}
	b := make([]byte, 0, size)
	b = be.AppendUint32(b, uint32(size))
	b = append(b, kind...)
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}

// replace 替换 path 处的子 box，并重建沿途的容器。
func replace(b, replacement box, path ...string) (box, error) {
	if len(path) == 0 {
		return replacement, nil
	}
	children, err := parse(b.body())
	if err != nil {
		return nil, err
	}
	parts := make([][]byte, len(children))
	for i, c := range children {
		if c.kind() == path[0] {
			if c, err = replace(c, replacement, path[1:]...); err != nil {
				return nil, err
			}
		}
		parts[i] = c
	}
	return makeBox(b.kind(), parts...), nil
}

// reader 依次读取大端字段，越界后保持错误状态并返回零值。
type reader struct {
	data []byte
	err  error
}

func (r *reader) bytes(n int) []byte {
	if n < 0 || n > len(r.data) {
		if r.err == nil {
			r.err = upstream.Invalid("MP4 字段不完整")
		}
		r.data = nil
		return make([]byte, max(min(n, 16), 0))
	}
	out := r.data[:n]
	r.data = r.data[n:]
	return out
}

func (r *reader) u8() uint8   { return r.bytes(1)[0] }
func (r *reader) u16() uint16 { return be.Uint16(r.bytes(2)) }
func (r *reader) u32() uint32 { return be.Uint32(r.bytes(4)) }
func (r *reader) u64() uint64 { return be.Uint64(r.bytes(8)) }

// full 读取 full box 的版本和标志。
func (r *reader) full() (version uint8, flags uint32) {
	v := r.u32()
	return uint8(v >> 24), v & 0xffffff
}

// sized 按版本读取 32 或 64 位字段。
func (r *reader) sized(version uint8) uint64 {
	if version == 1 {
		return r.u64()
	}
	return uint64(r.u32())
}

// scale 计算 a*b/c 并按需向上取整，溢出时 ok 为 false。
func scale(a, b, c uint64, ceil bool) (_ uint64, ok bool) {
	hi, lo := bits.Mul64(a, b)
	if ceil {
		var carry uint64
		lo, carry = bits.Add64(lo, c-1, 0)
		hi += carry
	}
	if hi >= c {
		return 0, false
	}
	q, _ := bits.Div64(hi, lo, c)
	return q, true
}

// delayTicks 把毫秒换算成时间刻度，向上取整。
func delayTicks(milliseconds int, timescale uint32) uint64 {
	return (uint64(milliseconds)*uint64(timescale) + 999) / 1000
}
