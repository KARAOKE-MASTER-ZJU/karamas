package mp4

import (
	"cmp"
	"crypto/aes"
	"crypto/cipher"
	"math"
	"slices"

	"karamas/core/upstream"
)

// Key 16 字节的 KID 或 AES-128 密钥。
type Key [16]byte

// encryption 一组样本的加密参数。
type encryption struct {
	kid       Key
	ivSize    int
	protected bool
}

// Track 单轨 CENC/AES-CTR 初始化段。解密保持样本布局和时间戳。
type Track struct {
	// Initialization 去掉加密描述后的初始化段，长度与原来相同。
	Initialization []byte
	Timescale      uint32

	id         uint32
	defaults   sampleDefaults
	encryption *encryption
}

func parseEncryption(data []byte) (encryption, error) {
	r := reader{data: data}
	var e encryption
	r.u8()
	pattern, protected := r.u8(), r.u8()
	e.ivSize = int(r.u8())
	e.kid = Key(r.bytes(16))
	e.protected = protected == 1
	if r.err != nil || pattern != 0 || protected > 1 || e.protected && e.ivSize != 8 && e.ivSize != 16 {
		return e, upstream.Invalid("不支持的 CENC 加密参数")
	}
	return e, nil
}

// free 把 box 改成等长的 free，其余位置不变，样本偏移无需重写。
func (b box) free() { copy(b[4:8], "free") }

// NewTrack 解析初始化段。未加密的 H.264、AAC 轨道也可使用。
func NewTrack(initialization []byte) (*Track, error) {
	data := append([]byte(nil), initialization...)
	root, err := parse(data)
	if err != nil {
		return nil, err
	}
	moov := find(root, "moov")
	if moov == nil {
		return nil, upstream.Invalid("MP4 缺少 moov")
	}
	traks, err := childrenOf(moov, "trak")
	if err != nil {
		return nil, err
	}
	if len(traks) != 1 {
		return nil, upstream.Invalid("初始化段必须只包含一条轨道")
	}
	t := &Track{Initialization: data}
	if t.id, t.Timescale, err = trackHeader(traks[0]); err != nil {
		return nil, err
	}
	if t.defaults, err = trackDefaults(moov, t.id); err != nil {
		return nil, err
	}
	stsd, err := child(traks[0], "mdia", "minf", "stbl", "stsd")
	if err != nil {
		return nil, err
	}
	if t.encryption, err = clearDescription(stsd); err != nil {
		return nil, err
	}
	pssh, err := childrenOf(moov, "pssh")
	if err != nil {
		return nil, err
	}
	for _, b := range append(pssh, root...) {
		if b.kind() == "pssh" {
			b.free()
		}
	}
	return t, nil
}

// clearDescription 就地把样本描述改成未加密的格式，返回默认的加密参数；轨道本来未加密时为 nil。
func clearDescription(stsd box) (*encryption, error) {
	r := reader{data: stsd.body()}
	r.full()
	count := r.u32()
	entries, err := parse(r.data)
	if err != nil || r.err != nil || count != 1 || len(entries) != 1 {
		return nil, upstream.Invalid("初始化段必须只包含一个样本描述")
	}
	entry := entries[0]
	original, config, fixed := "avc1", "avcC", 78
	switch entry.kind() {
	case "encv", "avc1":
	case "enca", "mp4a":
		original, config, fixed = "mp4a", "esds", 28
	default:
		return nil, upstream.Invalid("不支持的直播编码格式：%q", entry.kind())
	}
	if len(entry.body()) < fixed {
		return nil, upstream.Invalid("样本描述不完整")
	}
	extra := entry.body()[fixed:]
	parts, err := parse(extra)
	if err != nil {
		return nil, err
	}
	if find(parts, config) == nil {
		return nil, upstream.Invalid("缺少编码配置")
	}
	var result *encryption
	if entry.kind() != original {
		sinf := find(parts, "sinf")
		if sinf == nil {
			return nil, upstream.Invalid("MP4 缺少加密描述")
		}
		e, err := parseProtection(sinf, original)
		if err != nil {
			return nil, err
		}
		result = &e
		copy(entry[4:8], original)
	}
	for _, p := range parts {
		if p.kind() == "sinf" {
			p.free()
		}
	}
	// 编码配置放在最前，兼容只检查首个子 box 的播放端；整体大小不变。
	slices.SortStableFunc(parts, func(a, b box) int {
		rank := func(p box) int {
			if p.kind() == config {
				return 0
			}
			return 1
		}
		return cmp.Compare(rank(a), rank(b))
	})
	var ordered []byte
	for _, p := range parts {
		ordered = append(ordered, p...)
	}
	copy(extra, ordered)
	return result, nil
}

func parseProtection(sinf box, original string) (encryption, error) {
	var none encryption
	schm, err := child(sinf, "schm")
	if err != nil {
		return none, err
	}
	if b := schm.body(); len(b) < 8 || string(b[4:8]) != "cenc" {
		return none, upstream.Invalid("当前只支持 CENC/AES-CTR")
	}
	frma, err := child(sinf, "frma")
	if err != nil {
		return none, err
	}
	if string(frma.body()) != original {
		return none, upstream.Invalid("加密描述与媒体格式不匹配")
	}
	tenc, err := child(sinf, "schi", "tenc")
	if err != nil {
		return none, err
	}
	r := reader{data: tenc.body()}
	if version, _ := r.full(); r.err != nil || version > 1 {
		return none, upstream.Invalid("不支持的 tenc 版本")
	}
	return parseEncryption(r.data)
}

// Decrypt 就地解密一个分片。出错时 data 可能已改写一部分，不能再使用。
func (t *Track) Decrypt(data []byte, keys map[Key]Key) error {
	if t.encryption == nil {
		return nil
	}
	root, err := parse(data)
	if err != nil {
		return err
	}
	var media, used []upstream.Range
	for _, b := range root {
		if b.kind() == "mdat" {
			end := int64(offsetIn(data, b) + len(b))
			media = append(media, upstream.Range{Start: end - int64(len(b.body())), End: end})
		}
	}
	for _, moof := range root {
		if moof.kind() != "moof" {
			continue
		}
		trafs, err := childrenOf(moof, "traf")
		if err != nil {
			return err
		}
		for _, traf := range trafs {
			ranges, err := t.decryptRun(data, traf, int64(offsetIn(data, moof)), media, keys)
			if err != nil {
				return err
			}
			used = append(used, ranges...)
		}
	}
	if len(used) == 0 {
		return upstream.Invalid("分片没有媒体样本")
	}
	slices.SortFunc(used, func(a, b upstream.Range) int { return cmp.Compare(a.Start, b.Start) })
	for i := 1; i < len(used); i++ {
		if used[i-1].End > used[i].Start {
			return upstream.Invalid("CENC 样本数据相互重叠")
		}
	}
	return nil
}

// decryptRun 解密一个 traf 的全部样本，返回各样本的位置。
func (t *Track) decryptRun(data []byte, traf box, moofOffset int64, media []upstream.Range, keys map[Key]Key) ([]upstream.Range, error) {
	if id, err := fragmentTrackID(traf); err != nil {
		return nil, err
	} else if id != t.id {
		return nil, upstream.Invalid("分片轨道与初始化段不匹配")
	}
	samples, err := fragmentSamples(traf, moofOffset, t.defaults)
	if err != nil {
		return nil, err
	}
	children, err := parse(traf.body())
	if err != nil {
		return nil, err
	}
	settings, err := sampleGroups(children, *t.encryption, len(samples))
	if err != nil {
		return nil, err
	}
	var info reader
	var subsamples bool
	if slices.ContainsFunc(settings, func(e encryption) bool { return e.protected }) {
		senc := find(children, "senc")
		if senc == nil {
			return nil, upstream.Invalid("分片缺少 CENC 样本描述")
		}
		info.data = senc.body()
		_, flags := info.full()
		if count := info.u32(); info.err != nil || flags&^2 != 0 || int(count) != len(samples) || senc.body()[0] != 0 {
			return nil, upstream.Invalid("CENC 样本描述无效")
		}
		subsamples = flags&2 != 0
	}
	ranges := make([]upstream.Range, len(samples))
	for i, s := range samples {
		r := upstream.Range{Start: s.offset, End: s.end()}
		if !slices.ContainsFunc(media, func(m upstream.Range) bool { return r.Start >= m.Start && r.End <= m.End }) {
			return nil, upstream.Invalid("CENC 样本超出媒体数据")
		}
		ranges[i] = r
		if settings[i].protected {
			if err := decryptSample(data[r.Start:r.End], &info, subsamples, settings[i], keys); err != nil {
				return nil, err
			}
		}
	}
	if len(info.data) != 0 {
		return nil, upstream.Invalid("CENC 样本描述长度不匹配")
	}
	for _, b := range children {
		switch b.kind() {
		case "senc", "saiz", "saio":
			b.free()
		case "sgpd", "sbgp":
			if isEncryptionGroup(b) {
				b.free()
			}
		}
	}
	return ranges, nil
}

func isEncryptionGroup(b box) bool {
	body := b.body()
	return len(body) >= 8 && string(body[4:8]) == "seig"
}

// sampleGroups 按 sbgp 的分组确定每个样本的加密参数，支持每个分片一个 seig 描述。
func sampleGroups(children []box, fallback encryption, count int) ([]encryption, error) {
	var local *encryption
	var mapping box
	for _, b := range children {
		if b.kind() != "sgpd" && b.kind() != "sbgp" || !isEncryptionGroup(b) {
			continue
		}
		if b.kind() == "sbgp" {
			mapping = b
			continue
		}
		r := reader{data: b.body()}
		version, _ := r.full()
		r.u32() // grouping_type
		if length, entries := r.u32(), r.u32(); r.err != nil || version != 1 || length != 20 || entries != 1 {
			return nil, upstream.Invalid("不支持的 CENC 密钥分组")
		}
		e, err := parseEncryption(r.data)
		if err != nil {
			return nil, err
		}
		local = &e
	}
	settings := slices.Repeat([]encryption{fallback}, count)
	if mapping == nil {
		if local != nil {
			return nil, upstream.Invalid("seig 缺少样本分组映射")
		}
		return settings, nil
	}
	r := reader{data: mapping.body()}
	version, _ := r.full()
	r.u32() // grouping_type
	if version == 1 {
		r.u32() // grouping_type_parameter
	}
	entries := r.u32()
	if r.err != nil || version > 1 {
		return nil, upstream.Invalid("sbgp 无效")
	}
	sample := 0
	for range entries {
		n, index := int64(r.u32()), r.u32()
		if r.err != nil || n > int64(count-sample) {
			return nil, upstream.Invalid("sbgp 样本数无效")
		}
		end := sample + int(n)
		switch {
		case index == 0:
		case index == 0x10001 && local != nil:
			// ISO 14496-12：从 1 起是轨道级索引，从 0x10001 起才引用分片内的分组。
			for i := sample; i < end; i++ {
				settings[i] = *local
			}
		default:
			return nil, upstream.Invalid("不支持的 CENC 分组索引：%#x", index)
		}
		sample = end
	}
	if sample != count || len(r.data) != 0 {
		return nil, upstream.Invalid("sbgp 未覆盖完整分片")
	}
	return settings, nil
}

// decryptSample 解密一个样本，info 依次提供 IV 和子样本描述。
func decryptSample(payload []byte, info *reader, subsamples bool, e encryption, keys map[Key]Key) error {
	key, ok := keys[e.kid]
	if !ok {
		return upstream.Invalid("直播密钥未覆盖当前分片，请重新播放")
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return err
	}
	// 每个样本独立使用 IV；8 字节 IV 的低 64 位从零计数。
	stream := &ctr64{block: block}
	copy(stream.iv[:], info.bytes(e.ivSize))
	count := uint16(0)
	if subsamples {
		count = info.u16()
	}
	if info.err != nil {
		return upstream.Invalid("CENC 样本描述不完整")
	}
	if count == 0 {
		stream.xor(payload)
		return nil
	}
	// 明文区不消耗密钥流，加密区之间也不能重新初始化计数器。
	for range count {
		start := int64(info.u16())
		end := start + int64(info.u32())
		if info.err != nil || end > int64(len(payload)) {
			return upstream.Invalid("CENC 子样本越界")
		}
		stream.xor(payload[start:end])
		payload = payload[end:]
	}
	if len(payload) != 0 {
		return upstream.Invalid("CENC 子样本未覆盖完整样本")
	}
	return nil
}

// ctr64 只在低 64 位计数的 AES-CTR。标准库的计数器会向高 64 位进位，回绕处须换用新的流。
type ctr64 struct {
	block  cipher.Block
	iv     [16]byte
	stream cipher.Stream
	// left 低 64 位回绕前剩余的字节数。
	left uint64
}

func (c *ctr64) xor(p []byte) {
	for len(p) > 0 {
		if c.left == 0 {
			c.stream = cipher.NewCTR(c.block, c.iv[:])
			c.left = math.MaxUint64
			if blocks := -be.Uint64(c.iv[8:]); blocks != 0 && blocks < c.left/aes.BlockSize {
				c.left = blocks * aes.BlockSize
			}
			clear(c.iv[8:]) // 回绕后从零计数
		}
		n := min(uint64(len(p)), c.left)
		c.stream.XORKeyStream(p[:n], p[:n])
		p = p[n:]
		c.left -= n
	}
}
