package bilibili

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// 广播协议只用到少数字段，按 protobuf 线格式直接读写，不引入代码生成和运行时依赖。
// 字段编号来自 bilitv-cloud-progress-go 附带的 bilibili/broadcast、metadata 和 rpc 定义。

const (
	wireVarint  = 0
	wireFixed64 = 1
	wireBytes   = 2
	wireFixed32 = 5
)

// message 正在编码的 protobuf 消息。与 proto3 一致，零值字段不写入。
type message []byte

func (m message) number(field int, value int64) message {
	if value == 0 {
		return m
	}
	m = binary.AppendUvarint(m, uint64(field)<<3|wireVarint)
	return binary.AppendUvarint(m, uint64(value))
}

func (m message) text(field int, value string) message {
	if value == "" {
		return m
	}
	return m.nested(field, message(value))
}

func (m message) nested(field int, value message) message {
	m = binary.AppendUvarint(m, uint64(field)<<3|wireBytes)
	m = binary.AppendUvarint(m, uint64(len(value)))
	return append(m, value...)
}

var errMalformed = errors.New("protobuf 消息无效")

// decode 依次把字段交给 set：整数在 number，其余类型的原始内容在 value。
func decode(data []byte, set func(field int, number int64, value []byte) error) error {
	next := func() (value uint64, ok bool) {
		value, n := binary.Uvarint(data)
		data = data[max(n, 0):]
		return value, n > 0
	}
	for len(data) > 0 {
		tag, ok := next()
		if !ok {
			return errMalformed
		}
		var number, size uint64
		switch tag & 7 {
		case wireVarint:
			number, ok = next()
		case wireBytes:
			size, ok = next()
		case wireFixed64:
			size = 8
		case wireFixed32:
			size = 4
		default:
			return errMalformed
		}
		if !ok || size > uint64(len(data)) {
			return errMalformed
		}
		value := data[:size]
		data = data[size:]
		if err := set(int(tag>>3), int64(number), value); err != nil {
			return err
		}
	}
	return nil
}

// frame 服务端发来的一条广播消息。
type frame struct {
	target    string
	id        int64
	sequence  int64
	needsAck  bool
	ackOrigin string
	kind      int64
	// status 业务状态码，0 表示成功。
	status  int64
	typeURL string
	body    []byte
}

func decodeFrame(data []byte) (f frame, err error) {
	err = decode(data, func(field int, _ int64, value []byte) error {
		switch field {
		case 1:
			return decode(value, f.setOption)
		case 2:
			f.target = string(value)
		case 3:
			return decode(value, func(field int, _ int64, value []byte) error {
				switch field {
				case 1:
					f.typeURL = string(value)
				case 2:
					f.body = value
				}
				return nil
			})
		}
		return nil
	})
	return f, err
}

func (f *frame) setOption(field int, number int64, value []byte) error {
	switch field {
	case 1:
		f.id = number
	case 2:
		f.sequence = number
	case 3:
		f.needsAck = number != 0
	case 4:
		return decode(value, func(field int, number int64, _ []byte) error {
			if field == 1 {
				f.status = number
			}
			return nil
		})
	case 5:
		f.ackOrigin = string(value)
	case 7:
		f.kind = number
	}
	return nil
}

// report 电视回传的播放状态。
type report struct {
	command  command
	aid, cid int64
	// position 单位为秒，只有进度通知里的值有意义。
	position int64
	// playback 投屏编号，由播放命令带给设备。
	playback string
	// duration 总时长毫秒数，未提供时为 0。
	duration int64
}

func decodeReport(f frame) (r report, err error) {
	if f.typeURL[strings.LastIndexByte(f.typeURL, '/')+1:] != "bilibili.broadcast.message.tv.ProjReply" {
		return r, errors.New("消息类型不是 ProjReply")
	}
	var extra []byte
	err = decode(f.body, func(field int, number int64, value []byte) error {
		switch field {
		case 1:
			r.command = command(number)
		case 3:
			r.aid = number
		case 4:
			r.cid = number
		case 8:
			r.position = number
		case 9:
			extra = value
		}
		return nil
	})
	if err != nil {
		return r, err
	}
	var state struct {
		Playback string `json:"bizSessionId"`
		Duration int64  `json:"duration"`
	}
	if err := json.Unmarshal(extra, &state); err != nil {
		return r, fmt.Errorf("extra 不是有效状态 JSON：%w", err)
	}
	r.playback, r.duration = state.Playback, state.Duration
	return r, nil
}
