package dlna

import (
	"context"
	"fmt"
	"math"
	"path"
	"strconv"
	"strings"

	"karamas/core/media/virtualfile"
)

const mimeHLS = "application/vnd.apple.mpegurl"

// Metadata 生成 DIDL-Lite 元数据。mime 为空时按地址扩展名推断。
// 不绑定 DLNA.ORG_PN：标称的编码档次与实际不符时，部分设备会拒绝播放。
func Metadata(title, mediaURL, mime string) string {
	if mime == "" {
		address := mediaURL
		if i := strings.IndexAny(address, "?#|"); i >= 0 {
			address = address[:i]
		}
		switch strings.ToLower(path.Ext(address)) {
		case ".ts":
			mime = virtualfile.MIMETS
		case ".m3u8":
			mime = mimeHLS
		default:
			mime = virtualfile.MIMEMP4
		}
	}
	return fmt.Sprintf(`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/">`+
		`<item id="0" parentID="-1" restricted="1"><dc:title>%s</dc:title>`+
		`<upnp:storageMedium>UNKNOWN</upnp:storageMedium><upnp:writeStatus>UNKNOWN</upnp:writeStatus>`+
		`<res protocolInfo="http-get:*:%s:*">%s</res><upnp:class>object.item.videoItem</upnp:class></item></DIDL-Lite>`,
		xmlEscaper.Replace(title), mime, xmlEscaper.Replace(mediaURL))
}

// ParseTime 把设备返回的 H:MM:SS、MM:SS 或秒数换算为整秒，小数部分舍去。
func ParseTime(value string) (seconds int, ok bool) {
	parts := strings.Split(strings.TrimSpace(value), ":")
	if len(parts) > 3 {
		return 0, false
	}
	last := len(parts) - 1
	whole, fraction, hasFraction := strings.Cut(parts[last], ".")
	if hasFraction && (fraction == "" || strings.Trim(fraction, "0123456789") != "") {
		return 0, false
	}
	parts[last] = whole
	total := int64(0)
	for i, part := range parts {
		n, err := strconv.ParseInt(part, 10, 32)
		// 只有时、分、秒齐全时的小时可以不小于 60。
		if err != nil || strings.ContainsAny(part, "+-") || (i > 0 || len(parts) < 3) && n >= 60 {
			return 0, false
		}
		total = total*60 + n
	}
	return int(total), total <= math.MaxInt32
}

func formatTime(seconds int) string {
	return fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
}

// setURI 设置媒体地址，metadata 为空时按地址生成。
func (d *Device) setURI(ctx context.Context, mediaURL, metadata string) error {
	logger.Infof("设置媒体URI: %s", mediaURL)
	if metadata == "" {
		metadata = Metadata(mediaURL, mediaURL, "")
	}
	_, err := d.transport(ctx, "SetAVTransportURI", true, "CurrentURI", mediaURL, "CurrentURIMetaData", metadata)
	return err
}

// play 发送播放指令，retry 只在换媒体起播时打开。
func (d *Device) play(ctx context.Context, retry bool) error {
	_, err := d.transport(ctx, "Play", retry, "Speed", "1")
	return err
}

func (d *Device) pause(ctx context.Context) error {
	_, err := d.transport(ctx, "Pause", false)
	return err
}

func (d *Device) stop(ctx context.Context) error {
	_, err := d.transport(ctx, "Stop", false)
	return err
}

func (d *Device) seek(ctx context.Context, seconds int) error {
	target := formatTime(seconds)
	logger.Infof("正在发送Seek指令，跳转至: %s", target)
	_, err := d.transport(ctx, "Seek", false, "Unit", "REL_TIME", "Target", target)
	return err
}

// position 同一次 GetPositionInfo 响应中的媒体地址和进度。
type position struct {
	uri string
	// current 设备没有返回有效位置时为 nil。
	current *int
	// total 未知时为 0。
	total int
}

func (d *Device) position(ctx context.Context) (position, error) {
	fields, err := d.transport(ctx, "GetPositionInfo", false)
	if err != nil {
		return position{}, err
	}
	p := position{uri: fields["TrackURI"]}
	if current, ok := ParseTime(fields["RelTime"]); ok {
		p.current = &current
	}
	p.total, _ = ParseTime(fields["TrackDuration"])
	return p, nil
}

func (d *Device) setVolume(ctx context.Context, volume int) error {
	_, err := d.rendering(ctx, "SetVolume", "DesiredVolume", strconv.Itoa(volume))
	return err
}

// volume 查询音量；字段缺失或无法解析时 ok 为 false。
func (d *Device) volume(ctx context.Context) (volume int, ok bool, err error) {
	fields, err := d.rendering(ctx, "GetVolume")
	if err != nil {
		return 0, false, err
	}
	n, parseErr := strconv.ParseUint(fields["CurrentVolume"], 10, 31)
	return int(n), parseErr == nil, nil
}
