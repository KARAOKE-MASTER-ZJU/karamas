package hls

import (
	"bytes"
	"encoding/binary"
	"slices"

	"karamas/core/upstream"
)

// PacketSize MPEG-TS 包长。只处理完整的包，时间戳以 90 kHz 为单位。
const PacketSize = 188

const ptsMask = 1<<33 - 1

var errProgramChanged = upstream.Invalid("TS 音视频 PID 已变化，请重新播放")

type packet = [PacketSize]byte

func pid(b []byte) uint16 { return binary.BigEndian.Uint16(b) & 0x1fff }

// starts 报告包是否为一段负载的开头。
func starts(p *packet) bool { return p[1]&0x40 != 0 }

// payload 返回有效包的 PID 和负载，跳过含 PCR 的自适应字段。
func payload(p *packet) (id uint16, data []byte, ok bool) {
	if p[0] != 0x47 || p[1]&0x80 != 0 || p[3]&0xc0 != 0 {
		return 0, nil, false
	}
	offset := 4
	switch p[3] >> 4 & 3 {
	case 1:
	case 3:
		length := int(p[4])
		if length > 0 && length < 7 && p[5]&0x10 != 0 {
			return 0, nil, false
		}
		offset = 5 + length
	default:
		return 0, nil, false
	}
	if offset >= PacketSize {
		return 0, nil, false
	}
	return pid(p[1:]), p[offset:], true
}

// section 返回 PSI 表的内容，不含校验码。只接受当前生效、完整且校验正确的单节表。
func section(data []byte, table byte) ([]byte, bool) {
	if len(data) == 0 || len(data) < 1+int(data[0])+3 {
		return nil, false
	}
	data = data[1+int(data[0]):]
	size := int(binary.BigEndian.Uint16(data[1:])&0xfff) + 3
	if data[0] != table || data[1]&0x80 == 0 || size < 12 || size > len(data) {
		return nil, false
	}
	data = data[:size]
	if data[5]&1 == 0 || data[6] != 0 || data[7] != 0 {
		return nil, false
	}
	crc := ^uint32(0)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for range 8 {
			carry := crc >> 31
			crc = crc<<1 ^ carry*0x04c11db7
		}
	}
	return data[:size-4], crc == 0
}

// parsePAT 返回唯一节目的编号和 PMT 所在的 PID。
func parsePAT(data []byte) (number, pmt uint16, ok bool) {
	data, valid := section(data, 0)
	if !valid || len(data)%4 != 0 {
		return 0, 0, false
	}
	for entry := range slices.Chunk(data[8:], 4) {
		n, id := binary.BigEndian.Uint16(entry), pid(entry[2:])
		if n == 0 {
			continue
		}
		if ok || id == 0 || id == 0x1fff {
			return 0, 0, false
		}
		number, pmt, ok = n, id, true
	}
	return number, pmt, ok
}

// program 节目的音视频 PID，各自按升序排列。
type program struct {
	number, pmt  uint16
	audio, video []uint16
}

func (p *program) equal(o *program) bool {
	return p.number == o.number && p.pmt == o.pmt && slices.Equal(p.audio, o.audio) && slices.Equal(p.video, o.video)
}

func parsePMT(data []byte, pmt uint16) *program {
	data, ok := section(data, 2)
	if !ok || len(data) < 12 {
		return nil
	}
	p := &program{number: binary.BigEndian.Uint16(data[3:]), pmt: pmt}
	descriptors := int(binary.BigEndian.Uint16(data[10:]) & 0xfff)
	if len(data) < 12+descriptors {
		return nil
	}
	for streams := data[12+descriptors:]; len(streams) > 0; {
		if len(streams) < 5 {
			return nil
		}
		id, size := pid(streams[1:]), int(binary.BigEndian.Uint16(streams[3:])&0xfff)
		if id == 0 || id == pmt || id == 0x1fff || len(streams) < 5+size {
			return nil
		}
		switch streams[0] {
		case 0x01, 0x02, 0x10, 0x1b, 0x24:
			p.video = append(p.video, id)
		case 0x03, 0x04, 0x0f, 0x11, 0x81, 0x87:
			p.audio = append(p.audio, id)
		}
		streams = streams[5+size:]
	}
	for _, id := range p.audio {
		if slices.Contains(p.video, id) {
			return nil
		}
	}
	slices.Sort(p.audio)
	slices.Sort(p.video)
	return p
}

// packets 依次给出 data 中完整的包。
func packets(data []byte) func(func(*packet) bool) {
	return func(yield func(*packet) bool) {
		for ; len(data) >= PacketSize; data = data[PacketSize:] {
			if !yield((*packet)(data)) {
				return
			}
		}
	}
}

// detectProgram 从分片开头找到同时含音频和视频的节目，没有时返回 nil。
func detectProgram(prefix []byte) *program {
	var number, pmt uint16
	known := false
	for p := range packets(prefix) {
		id, data, ok := payload(p)
		if !starts(p) || !ok {
			continue
		}
		if id == 0 {
			number, pmt, known = parsePAT(data)
		} else if known && id == pmt {
			if found := parsePMT(data, id); found != nil && found.number == number && len(found.audio) > 0 && len(found.video) > 0 {
				return found
			}
		}
	}
	return nil
}

// checkTable 核对节目表。只有校验正确的表才能说明换轨，损坏的表按异常包处理，valid 为 false。
func (p *program) checkTable(id uint16, data []byte) (valid bool, err error) {
	same := false
	if id == 0 {
		number, pmt, ok := parsePAT(data)
		valid, same = ok, number == p.number && pmt == p.pmt
	} else if found := parsePMT(data, id); found != nil {
		valid, same = true, found.equal(p)
	}
	if valid && !same {
		return false, errProgramChanged
	}
	return valid, nil
}

func (p *program) checkPrefix(prefix []byte) error {
	for packet := range packets(prefix) {
		id, data, ok := payload(packet)
		if starts(packet) && ok && (id == 0 || id == p.pmt) {
			if _, err := p.checkTable(id, data); err != nil {
				return err
			}
		}
	}
	return nil
}

// shift 延后一个包中的时间戳。包结构异常时 valid 为 false，且包保持原样。
func (p *program) shift(packet *packet, audio bool, ticks uint64) (valid bool, err error) {
	if packet[0] != 0x47 || packet[1]&0x80 != 0 {
		return false, nil
	}
	if !starts(packet) {
		return true, nil
	}
	id, pes, ok := payload(packet)
	if !ok {
		return false, nil
	}
	if id == 0 || id == p.pmt {
		return p.checkTable(id, pes)
	}
	targets, first, last := p.video, byte(0xe0), byte(0xef)
	if audio {
		targets, first, last = p.audio, 0xc0, 0xdf
	}
	if !slices.Contains(targets, id) {
		return true, nil
	}
	if len(pes) < 9 || !bytes.HasPrefix(pes, []byte{0, 0, 1}) || pes[6]&0xf0 != 0x80 {
		return false, nil
	}
	if stream := pes[3]; stream != 0xbd && stream != 0xfd && (stream < first || stream > last) {
		return false, nil
	}
	flags, header := pes[7]>>6, int(pes[8])
	size := int(binary.BigEndian.Uint16(pes[4:]))
	if 9+header > len(pes) || size != 0 && size < 3+header {
		return false, nil
	}
	switch {
	case flags == 0:
		return true, nil
	case flags == 2 && header >= 5, flags == 3 && header >= 10:
	default:
		return false, nil
	}
	// 所有字段都有效才写入，避免只改了一半的时间戳。
	pts, ok := readTimestamp(pes[9:14], flags)
	if !ok {
		return false, nil
	}
	if flags == 3 {
		dts, ok := readTimestamp(pes[14:19], 1)
		if !ok {
			return false, nil
		}
		if !audio {
			writeTimestamp(pes[14:19], dts+ticks)
		}
	}
	writeTimestamp(pes[9:14], pts+ticks)
	return true, nil
}

// readTimestamp 读取 PTS 或 DTS。33 位数值分成 3、15、15 位，每组的最低位必须是标记位 1。
func readTimestamp(b []byte, prefix byte) (uint64, bool) {
	if b[0]>>4 != prefix || b[0]&b[2]&b[4]&1 == 0 {
		return 0, false
	}
	return uint64(b[0]&14)<<29 | uint64(binary.BigEndian.Uint16(b[1:])>>1)<<15 | uint64(binary.BigEndian.Uint16(b[3:])>>1), true
}

func writeTimestamp(b []byte, value uint64) {
	value &= ptsMask
	b[0] = b[0]&0xf1 | byte(value>>30)<<1
	b[1] = byte(value >> 22)
	b[2] = byte(value>>14) | 1
	b[3] = byte(value >> 7)
	b[4] = byte(value<<1) | 1
}
