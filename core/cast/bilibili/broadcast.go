package bilibili

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
	"uuid"

	"karamas/core/cast"
	"karamas/core/log"
	"karamas/core/upstream"
)

const (
	tunnelEndpoint = "https://broadcast.chat.bilibili.com:7824/bilibili.broadcast.v1.BroadcastTunnel/CreateTunnel"
	service        = "/bilibili.broadcast.v1.Broadcast/"
	topicProj      = "/bilibili.broadcast.message.tv.Tv/Proj"
	topicProjCore  = "/bilibili.broadcast.message.tv.Tv/ProjCore"

	startTimeout      = 15 * time.Second
	heartbeatInterval = 25 * time.Second
	mobileBuild       = 8940300
	maxFrameBytes     = 4 << 20
)

var (
	broadcastLogger = log.New("BILI_BROADCAST")

	// tunnel 每次订阅独占一条直连的 HTTP/2 连接，断开后不复用。
	tunnel = &http.Client{Transport: func() *http.Transport {
		t := upstream.NewTransport(startTimeout, 0)
		t.Proxy = nil
		t.DisableKeepAlives = true
		t.Protocols = new(http.Protocols)
		t.Protocols.SetHTTP2(true)
		return t
	}()}
)

// receive 在后台接收设备回传并立即返回，播放命令不等待订阅。断流后再次调用会重连。
func (c *caster) receive() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.receiving {
		return
	}
	c.receiving = true
	go func() {
		err := c.subscribe(c.ctx)
		c.mu.Lock()
		c.receiving = false
		c.mu.Unlock()
		if c.ctx.Err() != nil {
			broadcastLogger.Infof("小电视广播连接已关闭")
			return
		}
		broadcastLogger.Warnf("小电视广播接收失败：%v；下次播放时重连", err)
	}()
}

// subscribe 订阅设备回传并处理到断流为止，返回断流原因。
func (c *caster) subscribe(ctx context.Context) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	deadline := time.AfterFunc(startTimeout, func() { cancel(errors.New("小电视广播订阅超时（15 秒）")) })
	defer deadline.Stop()
	err := c.exchange(ctx, func() { deadline.Stop() })
	return cmp.Or(context.Cause(ctx), err)
}

// exchange 建立双向流，完成鉴权和订阅后调用 ready。
func (c *caster) exchange(ctx context.Context, ready func()) error {
	broadcastLogger.Infof("正在连接小电视广播：%s", tunnelEndpoint)
	reader, writer := io.Pipe()
	// 请求体等待数据期间，HTTP/2 客户端不响应 ctx 取消，要靠请求体报错来断开。
	stop := context.AfterFunc(ctx, func() { writer.CloseWithError(context.Cause(ctx)) })
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tunnelEndpoint, reader)
	if err != nil {
		return err
	}
	c.setHeaders(req.Header)
	out := &sender{w: writer}
	// 服务端收到鉴权才会响应，要与请求同时发出。
	go out.send("Auth", "AuthReq", message(nil).text(1, uuid.New().String()).text(2, uuid.New().String()))
	resp, err := tunnel.Do(req)
	if err != nil {
		return fmt.Errorf("建立广播连接失败：%w", upstream.StripURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("创建广播双向流失败：HTTP %d", resp.StatusCode)
	}
	if code := resp.Header.Get("Grpc-Status"); code != "" {
		return fmt.Errorf("创建广播双向流失败：grpc-status=%s", code)
	}
	go out.heartbeat(ctx)

	authed := false
	pending := map[int64]bool{}
	subscribed := false
	for {
		f, err := readFrame(resp.Body)
		if err == io.EOF {
			if code := resp.Trailer.Get("Grpc-Status"); code != "" && code != "0" {
				return fmt.Errorf("广播流错误：grpc-status=%s", code)
			}
			return errors.New("服务端关闭了广播流")
		}
		if err != nil {
			return fmt.Errorf("读取广播流失败：%w", err)
		}
		if f.status != 0 {
			return fmt.Errorf("广播业务响应失败：code=%d", f.status)
		}
		if f.needsAck {
			ack := message(nil).number(1, f.id).text(2, f.ackOrigin).text(3, f.target).number(4, f.kind)
			if _, err := out.send("MessageAck", "MessageAckReq", ack); err != nil {
				return err
			}
		}
		switch f.target {
		case service + "Auth":
			if authed {
				continue
			}
			authed = true
			broadcastLogger.Infof("小电视广播鉴权成功，开始订阅 Proj / ProjCore")
			for _, topic := range []string{topicProj, topicProjCore} {
				sequence, err := out.send("Subscribe", "TargetPath", message(nil).text(1, topic))
				if err != nil {
					return err
				}
				pending[sequence] = true
			}
		case service + "Subscribe":
			if !pending[f.sequence] {
				continue
			}
			delete(pending, f.sequence)
			if len(pending) == 0 {
				broadcastLogger.Infof("小电视广播订阅就绪：Proj / ProjCore")
				subscribed = true
				ready()
			}
		case topicProj, topicProjCore:
			if subscribed {
				c.handleReport(f)
			}
		}
	}
}

// handleReport 用设备回传校正当前投屏的状态，忽略其他投屏的消息。
func (c *caster) handleReport(f frame) {
	// 核对投屏和更新状态共用一把锁，换歌后不会写入旧曲目的回传。
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.active
	if p == nil {
		return
	}
	r, err := decodeReport(f)
	if err != nil {
		broadcastLogger.Warnf("忽略无效电视状态：%v", err)
		return
	}
	// 部分通知省略 aid 和 cid，提供时必须与当前曲目一致。
	if r.playback != p.id || r.aid != 0 && uint64(r.aid) != p.aid || r.cid != 0 && uint64(r.cid) != p.cid {
		return
	}
	var position, total *int
	var playing *bool
	switch r.command {
	case cmdSeek:
		// 只有进度通知一定带位置，其余通知的零值不代表回到开头。
		if r.position >= 0 && r.position <= math.MaxInt32 {
			position = new(int(r.position))
		}
	case cmdPause, cmdStop:
		playing = new(false)
	case cmdResume:
		playing = new(true)
	case cmdDuration:
	default:
		return
	}
	if seconds := r.duration / 1000; seconds > 0 && seconds <= math.MaxInt32 {
		total = new(int(seconds))
	}
	broadcastLogger.Debugf("电视状态回传：cmd=%d，seek_ts=%d，总时长毫秒=%d，aid=%d，cid=%d，bizSessionId=%s",
		r.command, r.position, r.duration, r.aid, r.cid, r.playback)
	p.correct(func(t *cast.Timeline) { t.Report(position, total, playing) })
}

func (c *caster) setHeaders(h http.Header) {
	mid := strconv.FormatUint(c.mid, 10)
	eid := []byte(mid)
	const key = "ad1va46a7lza"
	for i := range eid {
		eid[i] ^= key[i%len(key)]
	}
	binaryHeader := func(name string, m message) { h.Set(name, base64.RawStdEncoding.EncodeToString(m)) }

	h.Set("Content-Type", "application/grpc")
	h.Set("TE", "trailers")
	h.Set("Authorization", "identify_v1 "+c.token)
	h.Set("Buvid", c.sender)
	h.Set("X-Bili-Mid", mid)
	binaryHeader("X-Bili-Aurora-Eid", eid)
	binaryHeader("X-Bili-Device-Bin", message(nil).number(2, mobileBuild).text(3, c.sender).
		text(4, "android").text(5, "android").text(6, "phone").text(7, "bili"))
	binaryHeader("X-Bili-Metadata-Bin", message(nil).text(1, c.token).text(2, "android").text(3, "phone").
		number(4, mobileBuild).text(5, "bili").text(6, c.sender).text(7, "android"))
	binaryHeader("X-Bili-Local-Bin", message(nil).text(4, "Asia/Shanghai"))
	binaryHeader("X-Bili-Network-Bin", message(nil).number(1, 1))
}

// sender 依次写出消息，编号与写出顺序一致。
type sender struct {
	mu       sync.Mutex
	w        io.Writer
	sequence int64
}

func (s *sender) send(method, kind string, body message) (sequence int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sequence = s.sequence
	s.sequence++
	options := message(nil).number(1, sequence).number(2, sequence).number(6, time.Now().UnixMilli())
	payload := message(nil).text(1, "type.googleapis.com/bilibili.broadcast.v1."+kind).nested(2, body)
	if _, err := s.w.Write(encodeFrame(message(nil).nested(1, options).text(2, service+method).nested(3, payload))); err != nil {
		return 0, fmt.Errorf("发送广播消息失败：%w", err)
	}
	return sequence, nil
}

func (s *sender) heartbeat(ctx context.Context) {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// 写失败说明连接已断，由读取一侧报告。
			if _, err := s.send("Heartbeat", "HeartbeatReq", nil); err != nil {
				return
			}
		}
	}
}

// encodeFrame 加上 gRPC 前缀：压缩标记和消息长度。
func encodeFrame(m message) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(m))), m...)
}

// readFrame 读取一条消息，流正常结束时返回 io.EOF。
func readFrame(r io.Reader) (frame, error) {
	var prefix [5]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return frame{}, err
	}
	size := binary.BigEndian.Uint32(prefix[1:])
	if prefix[0] != 0 || size > maxFrameBytes {
		return frame{}, errors.New("广播消息格式无效")
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return frame{}, io.ErrUnexpectedEOF
	}
	return decodeFrame(data)
}
