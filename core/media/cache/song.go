package cache

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"karamas/core/log"
	"karamas/core/media/virtualfile"
	"karamas/core/upstream"
)

const (
	blockBytes = 1 << 20
	// Capacity 一首歌最多占用的磁盘空间。
	Capacity = 256 << 20
	// 同时进行的上游下载数。
	parallel = 4
)

// ErrClosed 歌曲已切换，缓存随之作废。
var ErrClosed = errors.New("歌曲缓存已关闭")

var (
	errPinned    = errors.New("缓存块都在使用中")
	errAbandoned = errors.New("缓存块已无人等待")

	logger = log.New("DLNA1080_CACHE")
)

type key struct {
	source int
	number int64
}

// block 一个缓存块，占用文件中的一个槽位。除 done 和 err 外由 Song.mu 保护。
type block struct {
	slot int64
	used uint64
	// 正在等待或读取的数量，为 0 且下载已结束时才能淘汰。
	readers int
	loading bool
	cancel  context.CancelCauseFunc
	// 下载结束后关闭，之后 err 不再变化。
	done chan struct{}
	err  error
}

// Song 一首歌的上游媒体缓存。各块存放在同一个临时文件里，按最近使用情况复用槽位。
type Song struct {
	sources    []virtualfile.Source
	referer    string
	blockBytes int64
	limit      int

	ctx    context.Context
	cancel context.CancelCauseFunc
	slots  chan struct{}

	mu      sync.Mutex
	file    *os.File
	blocks  map[key]*block
	free    []int64
	tick    uint64
	pending int
	closed  bool

	streams streams
}

// New 创建歌曲缓存。segmentReferer 非空时表示来源是 HLS 分片：使用该 Referer，并兼容只提供完整分片的服务。
func New(sources []virtualfile.Source, segmentReferer string) (*Song, error) {
	return newSong(sources, segmentReferer, blockBytes, Capacity/blockBytes)
}

func newSong(sources []virtualfile.Source, referer string, size int64, limit int) (*Song, error) {
	if len(sources) == 0 {
		return nil, upstream.Invalid("缺少媒体来源")
	}
	for _, s := range sources {
		if s.Size <= 0 {
			return nil, upstream.Invalid("媒体来源长度无效")
		}
	}
	dir, err := Root()
	if err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(dir, "ktv-song-*")
	if err != nil {
		return nil, err
	}
	// 能先删除目录项的系统上，进程被杀也不会留下文件；Windows 要等关闭后再删。
	_ = os.Remove(file.Name())
	s := &Song{
		sources:    sources,
		referer:    referer,
		blockBytes: size,
		limit:      limit,
		slots:      make(chan struct{}, parallel),
		file:       file,
		blocks:     make(map[key]*block),
	}
	s.ctx, s.cancel = context.WithCancelCause(context.Background())
	return s, nil
}

// Close 中断全部读取和响应流；文件在最后一个读取结束后关闭并删除。
func (s *Song) Close() {
	s.cancel(ErrClosed)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.cleanup()
}

// cleanup 在关闭且无人使用后删除文件，调用时持有 mu。
func (s *Song) cleanup() {
	if s.closed && s.pending == 0 && s.file != nil {
		_ = s.file.Close()
		_ = os.Remove(s.file.Name())
		s.file = nil
	}
}

// Size 返回上游的文件长度。
func (s *Song) Size(source int) int64 { return s.sources[source].Size }

func (s *Song) blockRange(k key) upstream.Range {
	start := k.number * s.blockBytes
	return upstream.Range{Start: start, End: min(start+s.blockBytes, s.sources[k.source].Size)}
}

// piece 一次读取落在单个缓存块内的部分。
type piece struct {
	key    key
	offset int64
	data   []byte
}

// Span 从 Source 的 Offset 起填满 Data。
type Span struct {
	Source int
	Offset int64
	Data   []byte
}

// Read 填满各段数据，未缓存的块并发下载。
func (s *Song) Read(ctx context.Context, spans ...Span) error {
	var order []key
	pieces := make(map[key][]piece)
	for _, span := range spans {
		if span.Source < 0 || span.Source >= len(s.sources) || span.Offset < 0 || span.Offset+int64(len(span.Data)) > s.sources[span.Source].Size {
			return upstream.Invalid("缓存读取范围无效")
		}
		for data, offset := span.Data, span.Offset; len(data) > 0; {
			k := key{span.Source, offset / s.blockBytes}
			n := min(int64(len(data)), (k.number+1)*s.blockBytes-offset)
			if _, ok := pieces[k]; !ok {
				order = append(order, k)
			}
			pieces[k] = append(pieces[k], piece{k, offset - k.number*s.blockBytes, data[:n]})
			data, offset = data[n:], offset+n
		}
	}
	return s.each(ctx, order, func(ctx context.Context, k key) error {
		b, err := s.acquire(ctx, k)
		if err != nil {
			return err
		}
		defer s.release(k, b)
		for _, p := range pieces[k] {
			if _, err := s.file.ReadAt(p.data, b.slot*s.blockBytes+p.offset); err != nil {
				return err
			}
		}
		return nil
	})
}

// Warm 按播放顺序预取各部分所在的缓存块。
func (s *Song) Warm(ctx context.Context, parts []virtualfile.Part) error {
	var order []key
	seen := make(map[key]bool)
	for _, p := range parts {
		if p.Header || p.Range.Len() <= 0 {
			continue
		}
		for n := p.Range.Start / s.blockBytes; n <= (p.Range.End-1)/s.blockBytes; n++ {
			if k := (key{p.Source, n}); !seen[k] {
				seen[k] = true
				order = append(order, k)
			}
		}
	}
	return s.each(ctx, order, func(ctx context.Context, k key) error {
		b, err := s.acquire(ctx, k)
		if err == nil {
			s.release(k, b)
		}
		return err
	})
}

// each 依次为各块启动 f，同时运行的数量不超过下载并发数和缓存容量，任一失败即取消其余。
func (s *Song) each(ctx context.Context, keys []key, f func(context.Context, key) error) error {
	if len(keys) == 0 {
		return context.Cause(ctx)
	}
	if len(keys) == 1 {
		return f(ctx, keys[0])
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	limit := make(chan struct{}, min(parallel, s.limit))
	var wg sync.WaitGroup
	for _, k := range keys {
		limit <- struct{}{}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-limit }()
			if err := f(ctx, k); err != nil {
				cancel(err)
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

// acquire 等待块下载完成并占用它，用完后须调用 release。
func (s *Song) acquire(ctx context.Context, k key) (*block, error) {
	for {
		b, err := s.join(k)
		if err != nil {
			return nil, err
		}
		select {
		case <-b.done:
			err = b.err
		case <-ctx.Done():
			err = context.Cause(ctx)
		case <-s.ctx.Done():
			err = ErrClosed
		}
		if err == nil {
			return b, nil
		}
		s.release(k, b)
		// 上一批读取者都已离开，下载随之取消；仍需要这一块时重新下载。
		if err != errAbandoned {
			return nil, err
		}
	}
}

// join 找到或开始下载一块，并登记为它的读取者。
func (s *Song) join(k key) (*block, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	b := s.blocks[k]
	if b == nil {
		slot, err := s.slot()
		if err != nil {
			return nil, err
		}
		b = &block{slot: slot, loading: true, done: make(chan struct{})}
		var ctx context.Context
		ctx, b.cancel = context.WithCancelCause(s.ctx)
		s.blocks[k] = b
		s.pending++
		go s.download(ctx, k, b)
	}
	s.tick++
	b.used = s.tick
	b.readers++
	s.pending++
	return b, nil
}

// slot 取一个空闲槽位，满时淘汰最久未用的块，调用时持有 mu。
func (s *Song) slot() (int64, error) {
	if n := len(s.free); n > 0 {
		slot := s.free[n-1]
		s.free = s.free[:n-1]
		return slot, nil
	}
	if len(s.blocks) < s.limit {
		return int64(len(s.blocks)), nil
	}
	var oldest *block
	var victim key
	for k, b := range s.blocks {
		if b.readers == 0 && !b.loading && (oldest == nil || b.used < oldest.used) {
			victim, oldest = k, b
		}
	}
	if oldest == nil {
		return 0, errPinned
	}
	delete(s.blocks, victim)
	return oldest.slot, nil
}

func (s *Song) release(k key, b *block) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b.readers--
	s.pending--
	if b.readers == 0 && b.loading {
		b.cancel(errAbandoned)
	}
	s.cleanup()
}

func (s *Song) download(ctx context.Context, k key, b *block) {
	err := s.fetch(ctx, k, b.slot)
	if err != nil && ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	b.cancel(nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	b.loading, b.err = false, err
	if err != nil {
		// 失败的块不保留，下次读取重新下载。
		delete(s.blocks, k)
		s.free = append(s.free, b.slot)
	}
	close(b.done)
	s.pending--
	s.cleanup()
}

func (s *Song) fetch(ctx context.Context, k key, slot int64) error {
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	started := time.Now()
	source, r := s.sources[k.source], s.blockRange(k)
	var data []byte
	var err error
	if s.referer != "" {
		data, err = upstream.FetchSegmentRange(ctx, source.URL, r, source.Size, s.referer)
	} else {
		data, err = upstream.FetchRange(ctx, source.URL, r, source.Size)
	}
	if err != nil {
		return err
	}
	if _, err := s.file.WriteAt(data, slot*s.blockBytes); err != nil {
		return err
	}
	logger.Tracef("缓存未命中下载: source=%d, offset=%d, bytes=%d, fetch_ms=%d", k.source, r.Start, len(data), time.Since(started).Milliseconds())
	return nil
}
