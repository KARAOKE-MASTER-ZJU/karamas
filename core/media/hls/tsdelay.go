package hls

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"karamas/core/media/cache"
	"karamas/core/media/virtualfile"
	"karamas/core/parallel"
	"karamas/core/upstream"
)

// probeBytes 识别节目表时读取的分片开头长度。
const probeBytes = 128 * PacketSize

const probeTimeout = 5 * time.Second

// TSDelay 调整点播 TS 的声音偏移。只改写经过的字节，不改变长度和 PCR。
type TSDelay struct {
	program *program
	audio   bool
	ticks   uint64
	warned  atomic.Bool
	changed atomic.Bool

	mu      sync.Mutex
	checked map[int]bool
}

// newTSDelay 从首个分片的开头识别音视频轨道。milliseconds 为正时延后声音，为负时延后画面。
func newTSDelay(prefix []byte, milliseconds int) (*TSDelay, error) {
	p := detectProgram(prefix)
	if p == nil {
		return nil, upstream.Invalid("TS 首片未找到有效的音视频节目表")
	}
	return &TSDelay{program: p, audio: milliseconds > 0, ticks: uint64(max(milliseconds, -milliseconds)) * 90, checked: make(map[int]bool)}, nil
}

// NewCachedTSDelay 从歌曲缓存读取首个分片。
func NewCachedTSDelay(ctx context.Context, song *cache.Song, milliseconds int) (*TSDelay, error) {
	prefix, err := readPrefix(ctx, song, 0)
	if err != nil {
		return nil, err
	}
	d, err := newTSDelay(prefix, milliseconds)
	if err == nil {
		d.checked[0] = true
	}
	return d, err
}

func readPrefix(ctx context.Context, song *cache.Song, source int) ([]byte, error) {
	prefix := make([]byte, min(song.Size(source), probeBytes))
	return prefix, song.Read(ctx, virtualfile.Span{Source: source, Data: prefix})
}

// NewTSDelay 直接读取首个分片的开头。改用 HLS 播放往往是因为 HEAD 失败，因此不探测其他分片。
func NewTSDelay(ctx context.Context, first *url.URL, referer string, milliseconds int) (*TSDelay, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := segmentRequest(ctx, http.MethodGet, first, referer)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", upstream.Range{End: probeBytes}.Header())
	resp, err := upstream.Client.Do(req)
	if err != nil {
		return nil, upstream.StripURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, &upstream.StatusError{Action: "读取 TS 首片失败", Code: resp.StatusCode}
	}
	size := resp.ContentLength
	if resp.StatusCode == http.StatusPartialContent {
		_, total, _ := strings.Cut(resp.Header.Get("Content-Range"), "/")
		size, _ = strconv.ParseInt(total, 10, 64)
	}
	if size > 0 && size%PacketSize != 0 {
		return nil, upstream.Invalid("TS 首片长度未按 188 字节对齐")
	}
	prefix, err := io.ReadAll(io.LimitReader(resp.Body, probeBytes))
	if err != nil {
		return nil, upstream.StripURL(err)
	}
	return newTSDelay(prefix, milliseconds)
}

// checkPrefix 核对分片开头的节目表，音视频 PID 变化后不再改写任何数据。
func (d *TSDelay) checkPrefix(prefix []byte) error {
	err := d.program.checkPrefix(prefix)
	if err != nil {
		d.changed.Store(true)
	}
	return err
}

// rewrite 改写从包边界开始的数据，末尾不完整的包保持原样。
func (d *TSDelay) rewrite(data []byte) error {
	if d.changed.Load() {
		return errProgramChanged
	}
	for ; len(data) >= PacketSize; data = data[PacketSize:] {
		valid, err := d.program.shift((*[PacketSize]byte)(data), d.audio, d.ticks)
		if err != nil {
			d.changed.Store(true)
			return err
		}
		if !valid && !d.warned.Swap(true) {
			logger.Debugf("跳过异常 TS 包或跨包的 PES 头，保留原始字节")
		}
	}
	return nil
}

// Read 从缓存读取并改写各段数据，用法与 cache.Song 的 Read 相同。
func (d *TSDelay) Read(ctx context.Context, song *cache.Song, spans ...virtualfile.Span) error {
	if d == nil || d.ticks == 0 {
		return song.Read(ctx, spans...)
	}
	return parallel.Each(ctx, 4, len(spans), func(ctx context.Context, i int) error {
		return d.read(ctx, song, spans[i])
	})
}

func (d *TSDelay) read(ctx context.Context, song *cache.Song, span virtualfile.Span) error {
	if err := d.checkSource(ctx, song, span.Source); err != nil {
		return err
	}
	// 按完整的包读取和改写，再截取所需部分。
	size := int64(len(span.Data))
	start := span.Offset / PacketSize * PacketSize
	end := min((span.Offset+size+PacketSize-1)/PacketSize*PacketSize, song.Size(span.Source))
	data := span.Data
	if whole := end - start; whole != size {
		data = make([]byte, whole)
	}
	if err := song.Read(ctx, virtualfile.Span{Source: span.Source, Offset: start, Data: data}); err != nil {
		return err
	}
	if err := d.rewrite(data); err != nil {
		return err
	}
	if int64(len(data)) != size {
		copy(span.Data, data[span.Offset-start:])
	}
	return nil
}

// checkSource 定位可能直接落在另一片的中间，不能只依赖顺序播放时遇到的节目表。
func (d *TSDelay) checkSource(ctx context.Context, song *cache.Song, source int) error {
	d.mu.Lock()
	checked := d.checked[source]
	d.mu.Unlock()
	if checked {
		return nil
	}
	prefix, err := readPrefix(ctx, song, source)
	if err != nil {
		return err
	}
	if err := d.checkPrefix(prefix); err != nil {
		return err
	}
	d.mu.Lock()
	d.checked[source] = true
	d.mu.Unlock()
	return nil
}

// Stream 改写从分片开头读取的 TS 流，先核对开头的节目表。
func (d *TSDelay) Stream(r io.Reader) (io.Reader, error) {
	buffered := bufio.NewReaderSize(r, probeBytes)
	prefix, err := buffered.Peek(probeBytes)
	if err != nil && err != io.EOF {
		return nil, upstream.StripURL(err)
	}
	if err := d.checkPrefix(prefix); err != nil {
		return nil, err
	}
	// 只露出 Read：io.Copy 会用 bufio.Reader 的 WriteTo 绕过缓冲，直接拿不足一个包的 p 读取。
	return struct{ io.Reader }{bufio.NewReaderSize(packetReader{d, buffered}, 32*PacketSize)}, nil
}

// packetReader 每次读取整数个包并就地改写；外层的 bufio.Reader 保证 p 至少能放下一个包。
type packetReader struct {
	delay  *TSDelay
	source io.Reader
}

func (r packetReader) Read(p []byte) (int, error) {
	n, err := io.ReadFull(r.source, p[:len(p)/PacketSize*PacketSize])
	if err == io.ErrUnexpectedEOF {
		err = io.EOF
	}
	if err := r.delay.rewrite(p[:n]); err != nil {
		return 0, err
	}
	return n, err
}
